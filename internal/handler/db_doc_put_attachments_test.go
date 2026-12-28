package handler

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// relatedBody builds a body in the format the CouchDB replicator sends.
func relatedBody(doc string, parts ...[3]string) string {
	var b bytes.Buffer
	b.WriteString("--xyz\r\nContent-Type: application/json\r\n\r\n" + doc)
	for _, p := range parts { // name, encoding, content
		b.WriteString("\r\n--xyz\r\nContent-Disposition: attachment; filename=\"" + p[0] + "\"\r\nContent-Type: text/plain\r\n")
		if p[1] != "" {
			b.WriteString("Content-Encoding: " + p[1] + "\r\n")
		}
		b.WriteString("Content-Length: " + strconv.Itoa(len(p[2])) + "\r\n\r\n" + p[2])
	}
	b.WriteString("\r\n--xyz--")
	return b.String()
}

func putRelated(t *testing.T, url, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "PUT", url, bytes.NewReader([]byte(body)))
	require.NoError(t, err)
	req.SetBasicAuth("admin", "secret")
	req.Header.Set("Content-Type", `multipart/related; boundary="xyz"`)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close() //nolint:errcheck
	var out bytes.Buffer
	_, err = out.ReadFrom(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, out.String()
}

func revFromBody(t *testing.T, body string) string {
	t.Helper()
	var res SimpleDocResponse
	require.NoError(t, json.Unmarshal([]byte(body), &res), body)
	return res.Rev
}

func TestPutDoc_AttachmentsKeepReplicatedRevision(t *testing.T) {
	s, url, cleanup := setupMultiAuthTest(t)
	defer cleanup()
	db, err := s.CreateDatabase(t.Context(), "att")
	require.NoError(t, err)
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write([]byte("two"))
	require.NoError(t, w.Close())
	const rev = `"_rev":"3-c","_revisions":{"start":3,"ids":["c","b","a"]}`

	t.Run("inline", func(t *testing.T) {
		code, _, body := rawAs(t, "admin", "secret", "PUT", url+"/att/inline?new_edits=false",
			`{`+rev+`,"_attachments":{"1.txt":{"content_type":"text/plain","data":"b25l"},"2.txt":{"content_type":"text/plain","data":"dHdv"}}}`)
		require.Equal(t, http.StatusCreated, code, body)
		assert.Equal(t, "3-c", revFromBody(t, body))
	})
	t.Run("multipart", func(t *testing.T) {
		code, body := putRelated(t, url+"/att/multipart?new_edits=false", relatedBody(
			`{"_id":"multipart",`+rev+`,"_attachments":{`+
				`"1.txt":{"content_type":"text/plain","revpos":2,"length":3,"follows":true},`+
				`"2.txt":{"content_type":"text/plain","revpos":3,"length":3,"encoding":"gzip","encoded_length":`+strconv.Itoa(gz.Len())+`,"follows":true}}}`,
			[3]string{"1.txt", "", "one"}, [3]string{"2.txt", "gzip", gz.String()}))
		require.Equal(t, http.StatusCreated, code, body)
		assert.Equal(t, "3-c", revFromBody(t, body))
	})
	for _, id := range []string{"inline", "multipart"} {
		doc, err := db.GetDocument(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, doc)
		assert.Equal(t, "3-c", doc.Rev, id)
		assert.Equal(t, []string{"3-c", "2-b", "1-a"}, doc.RevHistory, id)
		assert.Len(t, doc.Attachments, 2, id)
		for name, want := range map[string]string{"1.txt": "one", "2.txt": "two"} {
			_, h, body := rawAs(t, "admin", "secret", "GET", url+"/att/"+id+"/"+name, "")
			assert.Equal(t, want, body, id+"/"+name)
			assert.Equal(t, "text/plain", h.Get("Content-Type"), id+"/"+name)
		}
	}
}

// A document and its attachments are written together as one revision.
func TestPutDoc_AttachmentsCreateOneRevision(t *testing.T) {
	s, url, cleanup := setupMultiAuthTest(t)
	defer cleanup()
	db, err := s.CreateDatabase(t.Context(), "att")
	require.NoError(t, err)

	const inline = `"_attachments":{"1.txt":{"content_type":"text/plain","data":"b25l"},"2.txt":{"content_type":"text/plain","data":"dHdv"}}`
	code, _, body := rawAs(t, "admin", "secret", "PUT", url+"/att/inline", `{`+inline+`}`)
	require.Equal(t, http.StatusCreated, code, body)
	rev := revFromBody(t, body)
	assert.Regexp(t, "^1-", rev)

	// keep one attachment as stub, drop the other
	doc, err := db.GetDocument(t.Context(), "inline")
	require.NoError(t, err)
	stub := `{"_rev":"` + rev + `","_attachments":{"1.txt":{"stub":true,"content_type":"text/plain","length":3,"digest":"` + doc.Attachments["1.txt"].Digest + `"}}}`
	code, _, body = rawAs(t, "admin", "secret", "PUT", url+"/att/inline", stub)
	require.Equal(t, http.StatusCreated, code, body)
	assert.Regexp(t, "^2-", revFromBody(t, body))
	_, h, body := rawAs(t, "admin", "secret", "GET", url+"/att/inline/1.txt", "")
	assert.Equal(t, "one", body)
	assert.Equal(t, "text/plain", h.Get("Content-Type"))

	code, body = putRelated(t, url+"/att/multipart", relatedBody(
		`{"_attachments":{"1.txt":{"content_type":"text/plain","length":3,"follows":true},"2.txt":{"content_type":"text/plain","length":3,"follows":true}}}`,
		[3]string{"1.txt", "", "one"}, [3]string{"2.txt", "", "two"}))
	require.Equal(t, http.StatusCreated, code, body)
	assert.Regexp(t, "^1-", revFromBody(t, body))

	// nothing is written if an attachment is broken
	code, _, _ = rawAs(t, "admin", "secret", "PUT", url+"/att/bad", `{"_attachments":{"1.txt":{"data":"%%%"}}}`)
	assert.Equal(t, http.StatusBadRequest, code)
	code, _ = putRelated(t, url+"/att/bad", relatedBody(`{"_attachments":{"1.txt":{"length":3,"follows":true}}}`))
	assert.Equal(t, http.StatusBadRequest, code, "announced attachment is missing")
	doc, err = db.GetDocument(t.Context(), "bad")
	require.NoError(t, err)
	assert.Nil(t, doc)
}

func TestPutDoc_AttachmentEdgeCases(t *testing.T) {
	s, url, cleanup := setupMultiAuthTest(t)
	defer cleanup()
	db, err := s.CreateDatabase(t.Context(), "att")
	require.NoError(t, err)

	code, _, body := rawAs(t, "admin", "secret", "PUT", url+"/att/empty", `{"_attachments":{"e":{"content_type":"text/plain","data":""}}}`)
	require.Equal(t, http.StatusCreated, code, body)
	code, _, body = rawAs(t, "admin", "secret", "GET", url+"/att/empty/e", "")
	assert.Equal(t, http.StatusOK, code, body)
	assert.Empty(t, body)

	code, _, body = rawAs(t, "admin", "secret", "PUT", url+"/att/_local/l", `{"_attachments":{"a":{"content_type":"text/plain","data":"b25l"}}}`)
	require.Equal(t, http.StatusCreated, code, body)
	doc, err := db.GetDocument(t.Context(), "_local/l")
	require.NoError(t, err)
	assert.EqualValues(t, 3, doc.Attachments["a"].Length)

	// sending a revision again, as an interrupted replication does
	replicated := relatedBody(`{"_rev":"1-a","_attachments":{"a":{"content_type":"text/plain","length":3,"follows":true}}}`, [3]string{"a", "", "one"})
	for range 2 {
		code, body = putRelated(t, url+"/att/again?new_edits=false", replicated)
		require.Equal(t, http.StatusCreated, code, body)
		assert.Equal(t, "1-a", revFromBody(t, body))
	}

	// Neither the document nor temporary files remain if it's too large.
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	code, _, body = rawAs(t, "admin", "secret", "PUT", url+"/_config/couchdb/max_attachment_size", `"2"`)
	require.Equal(t, http.StatusOK, code, body)
	code, _, _ = rawAs(t, "admin", "secret", "PUT", url+"/att/large", `{"_attachments":{"a":{"data":"b25l"}}}`)
	assert.Equal(t, http.StatusRequestEntityTooLarge, code)
	code, _ = putRelated(t, url+"/att/large", replicated)
	assert.Equal(t, http.StatusRequestEntityTooLarge, code)
	doc, err = db.GetDocument(t.Context(), "large")
	require.NoError(t, err)
	assert.Nil(t, doc)
	files, err := os.ReadDir(tmp)
	require.NoError(t, err)
	assert.Empty(t, files)
}
