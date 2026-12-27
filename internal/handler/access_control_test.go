package handler

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goydb/goydb/internal/adapter/logger"
	"github.com/goydb/goydb/internal/adapter/storage"
	"github.com/goydb/goydb/internal/adapter/view/gojaview"
	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rawAs performs a request, with basic auth unless user is empty.
func rawAs(t *testing.T, user, password, method, url, body string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	require.NoError(t, err)
	if user != "" {
		req.SetBasicAuth(user, password)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close() //nolint:errcheck
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, resp.Header, string(b)
}

// setupUsers returns a server with the system databases and the regular users
// alice and bob (password "pw").
func setupUsers(t *testing.T) (*storage.Storage, string) {
	t.Helper()
	log := logger.NewNoLog()
	s, url, cleanup := setupMultiAuthTest(t,
		storage.WithValidateEngine("javascript", gojaview.NewValidateServerBuilder(log)))
	t.Cleanup(cleanup)
	require.NoError(t, s.EnsureSystemDatabases(t.Context()))
	for _, name := range []string{"alice", "bob"} {
		code, _, body := rawAs(t, "admin", "secret", "PUT", url+"/_users/org.couchdb.user:"+name,
			`{"name":"`+name+`","type":"user","roles":[],"password":"pw"}`)
		require.Equal(t, http.StatusCreated, code, body)
	}
	return s, url
}

func TestAccess_ServerEndpointsRequireAdmin(t *testing.T) {
	_, url := setupUsers(t)
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/_config", ""},
		{"GET", "/_config/couch_httpd_auth", ""},
		{"GET", "/_config/log/level", ""},
		{"PUT", "/_config/httpd/authentication_handlers", `"proxy_authentication_handler"`},
		{"DELETE", "/_config/log/level", ""},
		{"GET", "/_node/_local/_config", ""},
		{"PUT", "/_node/_local/_config/log/level", `"debug"`},
		{"POST", "/_node/_local/_config/_reload", ""},
		{"GET", "/_node/_local/_stats", ""},
		{"GET", "/_node/_local/_system", ""},
		{"GET", "/_node/_local/_versions", ""},
		{"GET", "/_node/_local/_smoosh/status", ""},
		{"POST", "/_node/_local/_restart", ""},
		{"GET", "/_cluster_setup", ""},
		{"POST", "/_cluster_setup", `{"action":"finish_cluster"}`},
		{"GET", "/_scheduler/jobs", ""},
		{"GET", "/_scheduler/docs", ""},
		{"GET", "/_scheduler/docs/x", ""},
		{"GET", "/_reshard", ""},
		{"PUT", "/_reshard/state", "{}"},
		{"GET", "/_reshard/jobs", ""},
	} {
		code, _, _ := rawAs(t, "", "", tc.method, url+tc.path, tc.body)
		assert.Equal(t, http.StatusUnauthorized, code, "anonymous %s %s", tc.method, tc.path)
		code, _, _ = rawAs(t, "alice", "pw", tc.method, url+tc.path, tc.body)
		assert.Equal(t, http.StatusUnauthorized, code, "alice %s %s", tc.method, tc.path)
	}
}

func TestAccess_DatabaseEndpointsRequireMember(t *testing.T) {
	s, url := setupUsers(t)
	db, err := s.CreateDatabase(t.Context(), "private")
	require.NoError(t, err)
	_, err = db.PutDocument(t.Context(), &model.Document{ID: "doc", Data: map[string]interface{}{}})
	require.NoError(t, err)

	for _, tc := range []struct{ method, path string }{
		{"HEAD", "/private/doc"},
		{"GET", "/private/_shards"},
		{"GET", "/private/_shards/doc"},
		{"POST", "/private/_sync_shards"},
		{"GET", "/private/_purged_infos_limit"},
		{"PUT", "/private/_purged_infos_limit"},
	} {
		code, _, _ := rawAs(t, "", "", tc.method, url+tc.path, "")
		assert.Equal(t, http.StatusUnauthorized, code, "%s %s", tc.method, tc.path)
	}
}

func TestAccess_AdminsAlwaysHaveAccess(t *testing.T) {
	s, url := setupUsers(t)
	db, err := s.CreateDatabase(t.Context(), "team")
	require.NoError(t, err)
	require.NoError(t, db.PutSecurity(t.Context(), &model.Security{
		Admins:  model.Admins{Names: []string{"alice"}},
		Members: model.Members{Names: []string{"carol"}},
	}))

	code, _, _ := rawAs(t, "admin", "secret", "GET", url+"/team/_security", "")
	assert.Equal(t, http.StatusOK, code, "server admin must not be locked out")
	code, _, _ = rawAs(t, "admin", "secret", "GET", url+"/team/_all_docs", "")
	assert.Equal(t, http.StatusOK, code, "server admin is a member of every db")
	code, _, _ = rawAs(t, "alice", "pw", "PUT", url+"/team/_security", `{"admins":{"names":["alice"]},"members":{"names":["carol"]}}`)
	assert.Equal(t, http.StatusOK, code, "database admin may manage the db")
	code, _, _ = rawAs(t, "alice", "pw", "GET", url+"/team/_all_docs", "")
	assert.Equal(t, http.StatusOK, code, "database admin is a member")
	code, _, _ = rawAs(t, "bob", "pw", "GET", url+"/team/_all_docs", "")
	assert.Equal(t, http.StatusUnauthorized, code)
}

func TestAccess_UsersDBOnlyOwnDocument(t *testing.T) {
	_, url := setupUsers(t)

	code, _, _ := rawAs(t, "alice", "pw", "GET", url+"/_users/org.couchdb.user:alice", "")
	assert.Equal(t, http.StatusOK, code)

	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/_users/org.couchdb.user:bob", ""},
		{"GET", "/_users/_all_docs?include_docs=true", ""},
		{"GET", "/_users/_changes?include_docs=true", ""},
		{"POST", "/_users/_find", `{"selector":{"type":"user"}}`},
		{"POST", "/_users/_bulk_get", `{"docs":[{"id":"org.couchdb.user:bob"}]}`},
		{"POST", "/_users/_bulk_docs", `{"docs":[]}`},
		{"GET", "/_users/_local/org.couchdb.user:alice", ""},
	} {
		code, _, body := rawAs(t, "alice", "pw", tc.method, url+tc.path, tc.body)
		assert.Equal(t, http.StatusUnauthorized, code, "%s %s", tc.method, tc.path)
		assert.NotContains(t, body, "derived_key")
	}
}

func TestAccess_NoPrivilegeEscalationViaNewEditsFalse(t *testing.T) {
	_, url := setupUsers(t)

	code, _, body := rawAs(t, "alice", "pw", "GET", url+"/_users/org.couchdb.user:alice", "")
	require.Equal(t, http.StatusOK, code)
	var doc map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(body), &doc))
	doc["_rev"] = "9-ffffffffffffffffffffffffffffffff"
	doc["roles"] = []string{"_admin"}
	b, err := json.Marshal(doc)
	require.NoError(t, err)

	code, _, _ = rawAs(t, "alice", "pw", "PUT", url+"/_users/org.couchdb.user:alice?new_edits=false", string(b))
	assert.Equal(t, http.StatusForbidden, code)
	code, _, _ = rawAs(t, "alice", "pw", "PUT", url+"/pwned", "")
	assert.Equal(t, http.StatusUnauthorized, code, "alice must not become server admin")
}

func TestAccess_CopyAndAttachmentsRunValidation(t *testing.T) {
	s, url := setupUsers(t)
	db, err := s.CreateDatabase(t.Context(), "ro")
	require.NoError(t, err)
	require.NoError(t, db.PutSecurity(t.Context(), &model.Security{}))
	_, err = db.PutDocument(t.Context(), &model.Document{ID: "doc", Data: map[string]interface{}{"a": 1}})
	require.NoError(t, err)
	_, err = db.PutDocument(t.Context(), &model.Document{ID: "_design/ro", Data: map[string]interface{}{
		"language":            "javascript",
		"validate_doc_update": `function(n,o,u){ if (u.roles.indexOf('_admin') === -1) throw({forbidden:'read only'}); }`,
	}})
	require.NoError(t, err)

	code, _, _ := rawAs(t, "alice", "pw", "PUT", url+"/ro/x", "{}")
	require.Equal(t, http.StatusForbidden, code)

	req, err := http.NewRequestWithContext(t.Context(), "COPY", url+"/ro/doc", nil)
	require.NoError(t, err)
	req.SetBasicAuth("alice", "pw")
	req.Header.Set("Destination", "copied")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "COPY")

	code, _, _ = rawAs(t, "alice", "pw", "PUT", url+"/ro/doc/a.txt", "x")
	assert.Equal(t, http.StatusForbidden, code, "attachment PUT")
}

func TestBulkDocs_MalformedDocsDoNotPanic(t *testing.T) {
	_, url := setupUsers(t)
	code, _, body := rawAs(t, "admin", "secret", "PUT", url+"/bulk", "")
	require.Equal(t, http.StatusCreated, code, body)

	code, _, body = rawAs(t, "admin", "secret", "POST", url+"/bulk/_bulk_docs", `{"docs":[{"_id":"ghost","_rev":"1-a","_deleted":true},{"_id":"ok"}]}`)
	assert.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, `"not_found"`)
	assert.Contains(t, body, `"ok":true`)

	code, _, _ = rawAs(t, "admin", "secret", "POST", url+"/bulk/_bulk_docs", `{"docs":[null]}`)
	assert.Equal(t, http.StatusBadRequest, code)

	code, _, body = rawAs(t, "admin", "secret", "POST", url+"/bulk/_bulk_docs", `{"new_edits":false,"docs":[{"_id":"norev"}]}`)
	assert.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, `"error"`)
}

func TestWriteError_ContentType(t *testing.T) {
	_, url := setupUsers(t)
	code, h, _ := rawAs(t, "admin", "secret", "GET", url+"/missing", "")
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, "application/json", h.Get("Content-Type"))
}

func TestUUIDs_CountIsBounded(t *testing.T) {
	_, url := setupUsers(t)
	for _, count := range []string{"-1", "1001", "99999999999"} {
		code, _, _ := rawAs(t, "", "", "GET", url+"/_uuids?count="+count, "")
		assert.Equal(t, http.StatusBadRequest, code, count)
	}
	code, _, _ := rawAs(t, "", "", "GET", url+"/_uuids?count=1000", "")
	assert.Equal(t, http.StatusOK, code)
}

func TestDBCreate_RejectsInvalidNames(t *testing.T) {
	_, url := setupUsers(t)
	for _, name := range []string{"with.dot", "with.db"} {
		code, _, _ := rawAs(t, "admin", "secret", "PUT", url+"/"+name, "")
		assert.Equal(t, http.StatusBadRequest, code, name)
	}
}

func TestPost_UsesIDOfDocument(t *testing.T) {
	_, url := setupUsers(t)
	code, _, _ := rawAs(t, "admin", "secret", "PUT", url+"/post", "")
	require.Equal(t, http.StatusCreated, code)
	code, _, body := rawAs(t, "admin", "secret", "POST", url+"/post", `{"_id":"mine"}`)
	assert.Equal(t, http.StatusCreated, code)
	assert.Contains(t, body, `"id":"mine"`)
	code, _, _ = rawAs(t, "admin", "secret", "POST", url+"/post", `{"_id":"mine"}`)
	assert.Equal(t, http.StatusConflict, code)
	code, _, _ = rawAs(t, "admin", "secret", "POST", url+"/post", `{broken`)
	assert.Equal(t, http.StatusBadRequest, code)
}

func TestIndexInfo_MissingDesignDoc(t *testing.T) {
	_, url := setupUsers(t)
	code, _, _ := rawAs(t, "admin", "secret", "GET", url+"/_users/_design/none/_info", "")
	assert.Equal(t, http.StatusNotFound, code)
}

// Two leaves of one document in a single request: the winner must not depend on
// the order and the document may show up only once in the changes feed.
func TestBulkDocs_ReplicatesConflictingLeaves(t *testing.T) {
	_, url := setupUsers(t)
	code, _, _ := rawAs(t, "admin", "secret", "PUT", url+"/leaves", "")
	require.Equal(t, http.StatusCreated, code)
	code, _, body := rawAs(t, "admin", "secret", "POST", url+"/leaves/_bulk_docs",
		`{"new_edits":false,"docs":[{"_id":"d","_rev":"1-bbb"},{"_id":"d","_rev":"1-aaa"}]}`)
	require.Equal(t, http.StatusOK, code)
	require.NotContains(t, body, "error")
	_, _, body = rawAs(t, "admin", "secret", "GET", url+"/leaves/d?conflicts=true", "")
	assert.Contains(t, body, `"_rev":"1-bbb"`)
	assert.Contains(t, body, `"_conflicts":["1-aaa"]`)
	_, _, body = rawAs(t, "admin", "secret", "GET", url+"/leaves/_changes", "")
	assert.Equal(t, 1, strings.Count(body, `"id":"d"`), body)
}

func createDocs(t *testing.T, s *storage.Storage, name string, n int) {
	t.Helper()
	db, err := s.CreateDatabase(t.Context(), name)
	require.NoError(t, err)
	require.NoError(t, db.Transaction(t.Context(), func(tx port.DatabaseTx) error {
		for i := 0; i < n; i++ {
			_, err := tx.PutDocument(t.Context(), &model.Document{
				ID:   fmt.Sprintf("doc%05d", i),
				Data: map[string]interface{}{"n": float64(i)},
			})
			if err != nil {
				return err
			}
		}
		return nil
	}))
}

// The initial changes of a continuous feed must not be cut off, and none of the
// changes written while streaming may be dropped.
func TestChangesContinuous_CompleteUnderLoad(t *testing.T) {
	s, url := setupUsers(t)
	const initial, live = 1500, 100
	createDocs(t, s, "feed", initial)
	db, err := s.Database(t.Context(), "feed")
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), "GET", url+"/feed/_changes?feed=continuous&timeout=3000", nil)
	require.NoError(t, err)
	req.SetBasicAuth("admin", "secret")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close() //nolint:errcheck

	go func() {
		for i := 0; i < live; i++ {
			_, _ = db.PutDocument(context.Background(), &model.Document{ID: fmt.Sprintf("live%d", i), Data: map[string]interface{}{}})
		}
	}()

	seen := make(map[string]bool)
	scanner := bufio.NewScanner(resp.Body)
	for len(seen) < initial+live && scanner.Scan() {
		var c ChangeDoc
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &c))
		seen[c.ID] = true
	}
	assert.Len(t, seen, initial+live)
}

func TestChangesContinuous_WorksWithLoggingMiddleware(t *testing.T) {
	rec := httptest.NewRecorder()
	h := logger.NewHTTPLoggingMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, http.NewResponseController(w).Flush())
	}), logger.NewNoLog())
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	assert.True(t, rec.Flushed)
}

func TestChanges_FilteredFeedMakesProgress(t *testing.T) {
	s, url := setupUsers(t)
	createDocs(t, s, "filter", 50)

	var res struct {
		Results []ChangeDoc `json:"results"`
		LastSeq string      `json:"last_seq"`
		Pending int         `json:"pending"`
	}
	get := func(query, body string) {
		t.Helper()
		code, _, b := rawAs(t, "admin", "secret", "POST", url+"/filter/_changes?"+query, body)
		require.Equal(t, http.StatusOK, code)
		require.NoError(t, json.Unmarshal([]byte(b), &res), b)
	}

	// The limit applies to matching changes.
	get("limit=2&filter=_doc_ids", `{"doc_ids":["doc00030","doc00040","doc00045"]}`)
	require.Len(t, res.Results, 2)
	assert.Equal(t, "doc00040", res.Results[1].ID)
	assert.Equal(t, res.Results[1].Seq, res.LastSeq)

	// last_seq covers the changes that have been filtered out.
	get("filter=_doc_ids", `{"doc_ids":["none"]}`)
	assert.Empty(t, res.Results)
	assert.Equal(t, "50", res.LastSeq)
	assert.Zero(t, res.Pending)

	code, _, _ := rawAs(t, "admin", "secret", "GET", url+"/filter/_changes?filter=none/none", "")
	assert.Equal(t, http.StatusNotFound, code)
}

func TestChangesLongpoll_HeartbeatWhileWaiting(t *testing.T) {
	s, url := setupUsers(t)
	_, err := s.CreateDatabase(t.Context(), "hb")
	require.NoError(t, err)
	code, _, body := rawAs(t, "admin", "secret", "GET", url+"/hb/_changes?feed=longpoll&heartbeat=50&timeout=500", "")
	assert.Equal(t, http.StatusOK, code)
	assert.True(t, strings.HasPrefix(body, "\n"), "%q", body)
	assert.True(t, json.Valid([]byte(body)), "%q", body)
}

func TestFind_SkipAndBookmark(t *testing.T) {
	s, url := setupUsers(t)
	createDocs(t, s, "find", 20)
	type result struct {
		Docs []struct {
			N int `json:"n"`
		} `json:"docs"`
		Bookmark string `json:"bookmark"`
	}
	find := func(body string) (ns []int, bookmark string) {
		t.Helper()
		code, _, b := rawAs(t, "admin", "secret", "POST", url+"/find/_find", body)
		require.Equal(t, http.StatusOK, code, b)
		var res result
		require.NoError(t, json.Unmarshal([]byte(b), &res))
		for _, d := range res.Docs {
			ns = append(ns, d.N)
		}
		return ns, res.Bookmark
	}

	ns, _ := find(`{"selector":{"n":{"$gte":10}},"skip":2,"limit":3}`)
	assert.Equal(t, []int{12, 13, 14}, ns, "skip applies to matching documents")

	ns, bookmark := find(`{"selector":{"n":{"$gte":10}},"limit":3}`)
	assert.Equal(t, []int{10, 11, 12}, ns)
	ns, _ = find(`{"selector":{"n":{"$gte":10}},"limit":3,"bookmark":"` + bookmark + `"}`)
	assert.Equal(t, []int{13, 14, 15}, ns, "bookmark resumes after the last document")
}

func TestAccess_DesignDocsRequireDatabaseAdmin(t *testing.T) {
	s, url := setupUsers(t)
	db, err := s.CreateDatabase(t.Context(), "ddocs")
	require.NoError(t, err)
	require.NoError(t, db.PutSecurity(t.Context(), &model.Security{
		Admins:  model.Admins{Names: []string{"bob"}},
		Members: model.Members{Names: []string{"alice"}},
	}))
	base := url + "/ddocs"
	const index = `{"index":{"fields":["a"]},"ddoc":"idx","name":"idx"}`

	code, _, body := rawAs(t, "bob", "pw", "PUT", base+"/_design/d", `{"language":"javascript"}`)
	require.Equal(t, http.StatusCreated, code, body)
	var put struct {
		Rev string `json:"rev"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &put))

	for _, tt := range []struct{ method, path, body string }{
		{"PUT", "/_design/x", `{}`},
		{"PUT", "/_design/x?new_edits=false", `{"_rev":"1-a"}`},
		{"POST", "", `{"_id":"_design/x"}`},
		{"DELETE", "/_design/d?rev=" + put.Rev, ""},
		{"PUT", "/_design/d/file?rev=" + put.Rev, "x"},
		{"PUT", "/_design/x/file", "x"},
		{"DELETE", "/_design/d/file?rev=" + put.Rev, ""},
		{"POST", "/_index", index},
		{"DELETE", "/_index/idx/json/idx", ""},
	} {
		code, _, _ := rawAs(t, "alice", "pw", tt.method, base+tt.path, tt.body)
		assert.Equal(t, http.StatusUnauthorized, code, "%s %s", tt.method, tt.path)
	}

	for _, newEdits := range []string{"true", "false"} {
		code, _, body = rawAs(t, "alice", "pw", "POST", base+"/_bulk_docs",
			`{"new_edits":`+newEdits+`,"docs":[{"_id":"_design/x","_rev":"1-a"},{"_id":"ok`+newEdits+`","_rev":"1-a"}]}`)
		require.Equal(t, http.StatusOK, code)
		assert.Equal(t, 1, strings.Count(body, "unauthorized"), body)
	}

	// Copying to a design document
	code, _, body = rawAs(t, "alice", "pw", "PUT", base+"/src", `{}`)
	require.Equal(t, http.StatusCreated, code, body)
	req, err := http.NewRequest("COPY", base+"/src", nil)
	require.NoError(t, err)
	req.SetBasicAuth("alice", "pw")
	req.Header.Set("Destination", "_design/x")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	docs, _, err := db.AllDesignDocs(t.Context())
	require.NoError(t, err)
	assert.Len(t, docs, 1, "only the design document of the admin exists")

	// Reading is still allowed, and the database admin can create an index.
	code, _, _ = rawAs(t, "alice", "pw", "GET", base+"/_design/d", "")
	assert.Equal(t, http.StatusOK, code)
	code, _, body = rawAs(t, "bob", "pw", "POST", base+"/_index", index)
	assert.Equal(t, http.StatusCreated, code, body)
}
