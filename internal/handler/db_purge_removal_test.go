//go:build !nogoja

package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goydb/goydb/internal/adapter/storage"
	"github.com/goydb/goydb/internal/adapter/view/gojaview"
	"github.com/goydb/goydb/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func purge(t *testing.T, url, body string) map[string][]string {
	t.Helper()
	code, _, res := rawAs(t, "admin", "secret", "POST", url+"/_purge", body)
	require.Equal(t, http.StatusCreated, code, res)
	var out struct {
		Purged map[string][]string `json:"purged"`
	}
	require.NoError(t, json.Unmarshal([]byte(res), &out))
	return out.Purged
}

func TestPurge_RemovesDocument(t *testing.T) {
	s, url, cleanup := setupMultiAuthTest(t, storage.WithViewEngine("javascript", gojaview.NewViewServer))
	defer cleanup()
	ctx := t.Context()
	db, err := s.CreateDatabase(ctx, "p")
	require.NoError(t, err)
	url += "/p"

	code, _, body := rawAs(t, "admin", "secret", "PUT", url+"/_design/d", `{"language":"javascript","views":{"v":{"map":"function(doc){emit(doc.type, doc._id)}"}}}`)
	require.Equal(t, http.StatusCreated, code, body)
	revs := map[string]string{}
	for id, content := range map[string]string{"gone": "secret", "other": "shared", "kept": "shared"} {
		_, err := db.PutDocument(ctx, &model.Document{ID: id, Data: map[string]interface{}{"type": "purge"}})
		require.NoError(t, err)
		revs[id], err = db.PutAttachment(ctx, id, &model.Attachment{
			Filename: "a", ContentType: "text/plain", Reader: io.NopCloser(strings.NewReader(content)),
		})
		require.NoError(t, err)
	}
	putRevision(t, db, "tombstone", true, "2-b", "1-a")

	ids := func(path string) []string {
		t.Helper()
		code, _, body := rawAs(t, "admin", "secret", "GET", url+path, "")
		require.Equal(t, http.StatusOK, code, body)
		var res struct {
			Rows    []struct{ ID string } `json:"rows"`
			Results []struct{ ID string } `json:"results"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &res))
		out := []string{}
		for _, r := range append(res.Rows, res.Results...) {
			out = append(out, r.ID)
		}
		return out
	}
	const view = "/_design/d/_view/v"
	require.Eventually(t, func() bool { return len(ids(view)) == 3 }, 30*time.Second, 20*time.Millisecond)
	gone, err := db.GetDocument(ctx, "gone")
	require.NoError(t, err)
	blob := blobFile(t, s, gone.Attachments["a"].Digest)
	require.FileExists(t, blob)

	purged := purge(t, url, `{"gone":["`+revs["gone"]+`","9-unknown"],"other":["`+revs["other"]+`"],"tombstone":["2-b"],"kept":["9-unknown"],"missing":["1-a"]}`)
	assert.Equal(t, map[string][]string{
		"gone": {revs["gone"]}, "other": {revs["other"]}, "tombstone": {"2-b"}, "kept": {}, "missing": {},
	}, purged, "only lists what was removed")

	code, _, _ = rawAs(t, "admin", "secret", "GET", url+"/gone", "")
	assert.Equal(t, http.StatusNotFound, code)
	code, _, _ = rawAs(t, "admin", "secret", "GET", url+"/gone?rev="+revs["gone"], "")
	assert.Equal(t, http.StatusNotFound, code)
	assert.ElementsMatch(t, []string{"_design/d", "kept"}, ids("/_all_docs"))
	assert.ElementsMatch(t, []string{"_design/d", "kept"}, ids("/_changes"), "tombstones are removed too")
	assert.Equal(t, []string{"kept"}, ids(view))
	assert.NoFileExists(t, blob, "the content has to be removed too")
	code, _, body = rawAs(t, "admin", "secret", "GET", url+"/kept/a", "")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "shared", body, "still used by another document")

	// The database doesn't remember the document.
	code, _, body = rawAs(t, "admin", "secret", "PUT", url+"/gone", `{}`)
	require.Equal(t, http.StatusCreated, code, body)
	assert.Contains(t, body, `"rev":"1-`)
	putRevision(t, db, "tombstone", true, "2-b", "1-a")
	assert.Contains(t, ids("/_changes"), "tombstone")

	purged = purge(t, url, `{"kept":["`+revs["kept"]+`"]}`)
	assert.Len(t, purged["kept"], 1)
	assert.Equal(t, []string{"gone"}, ids(view), "only the new document remains")
}

// blobFile returns the path of the attachment content.
func blobFile(t *testing.T, s *storage.Storage, digest string) string {
	t.Helper()
	var path string
	require.NoError(t, filepath.WalkDir(s.Path(), func(p string, _ os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(filepath.ToSlash(p), digest[:2]+"/"+digest[2:4]+"/"+digest[4:]) {
			path = p
		}
		return err
	}))
	require.NotEmpty(t, path)
	return path
}

func TestPurge_Conflicts(t *testing.T) {
	s, url, cleanup := setupMultiAuthTest(t)
	defer cleanup()
	db, err := s.CreateDatabase(t.Context(), "p")
	require.NoError(t, err)
	url += "/p"
	putRevision(t, db, "d", false, "3-c", "2-b", "1-a")
	putRevision(t, db, "d", false, "2-y", "1-a")
	putRevision(t, db, "d", false, "2-x", "1-a")

	leaves := func() []string {
		docs, err := db.GetLeaves(t.Context(), "d")
		require.NoError(t, err)
		revs := []string{}
		for _, doc := range docs {
			revs = append(revs, doc.Rev)
		}
		return revs
	}
	winner := func() string {
		doc, err := db.GetDocument(t.Context(), "d")
		require.NoError(t, err)
		require.NotNil(t, doc)
		assert.Equal(t, doc.Rev, doc.Data["from"], "body belongs to the revision")
		return doc.Rev
	}

	assert.Empty(t, purge(t, url, `{"d":["2-b","1-a"]}`)["d"], "only leaves can be purged")
	assert.Equal(t, "3-c", winner())

	assert.Equal(t, []string{"2-x"}, purge(t, url, `{"d":["2-x","2-x"]}`)["d"])
	assert.Equal(t, "3-c", winner())
	assert.ElementsMatch(t, []string{"3-c", "2-y"}, leaves())

	assert.Equal(t, []string{"3-c"}, purge(t, url, `{"d":["3-c"]}`)["d"])
	assert.Equal(t, "2-y", winner())
	assert.Equal(t, []string{"2-y"}, leaves())

	assert.Equal(t, []string{"2-y"}, purge(t, url, `{"d":["2-y"]}`)["d"])
	doc, err := db.GetDocument(t.Context(), "d")
	require.NoError(t, err)
	assert.Nil(t, doc)
	assert.Empty(t, leaves())
}

func TestPurge_RequiresServerAdmin(t *testing.T) {
	s, url := setupUsers(t)
	db, err := s.CreateDatabase(t.Context(), "p")
	require.NoError(t, err)
	code, _, body := rawAs(t, "admin", "secret", "PUT", url+"/p/_security",
		`{"admins":{"names":["alice"],"roles":[]},"members":{"names":["bob"],"roles":[]}}`)
	require.Equal(t, http.StatusOK, code, body)
	putRevision(t, db, "d", false, "1-a")

	for _, user := range []string{"alice", "bob"} {
		code, _, _ := rawAs(t, user, "pw", "POST", url+"/p/_purge", `{"d":["1-a"]}`)
		assert.Equal(t, http.StatusUnauthorized, code, user)
	}
	doc, err := db.GetDocument(t.Context(), "d")
	require.NoError(t, err)
	assert.NotNil(t, doc)

	for _, body := range []string{`{"d":["invalid"]}`, `{"d":"1-a"}`, `[]`} {
		code, _, _ := rawAs(t, "admin", "secret", "POST", url+"/p/_purge", body)
		assert.Equal(t, http.StatusBadRequest, code, body)
	}
}
