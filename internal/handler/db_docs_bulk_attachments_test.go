package handler

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBulkDocs_InlineAttachments(t *testing.T) {
	s, url, cleanup := setupMultiAuthTest(t)
	defer cleanup()
	db, err := s.CreateDatabase(t.Context(), "inline")
	require.NoError(t, err)
	const att = `"_attachments":{"a.txt":{"content_type":"text/plain","data":"Y29udGVudA=="}}`
	for _, doc := range []string{
		`{"docs":[{"_id":"new",` + att + `}]}`,
		`{"new_edits":false,"docs":[{"_id":"replicated","_rev":"1-a",` + att + `}]}`,
	} {
		_, _, body := rawAs(t, "admin", "secret", "POST", url+"/inline/_bulk_docs", doc)
		require.NotContains(t, body, "error")
	}
	for _, id := range []string{"new", "replicated"} {
		_, h, body := rawAs(t, "admin", "secret", "GET", url+"/inline/"+id+"/a.txt", "")
		assert.Equal(t, "content", body, id)
		assert.Equal(t, "text/plain", h.Get("Content-Type"), id)
		doc, err := db.GetDocument(t.Context(), id)
		require.NoError(t, err)
		require.Contains(t, doc.Attachments, "a.txt")
		assert.EqualValues(t, 7, doc.Attachments["a.txt"].Length)
		assert.True(t, doc.Attachments["a.txt"].Stub)
	}

	_, _, body := rawAs(t, "admin", "secret", "POST", url+"/inline/_bulk_docs",
		`{"docs":[{"_id":"bad","_attachments":{"a.txt":{"data":"%%%"}}},{"_id":"good"}]}`)
	assert.Contains(t, body, "invalid base64")
	assert.Contains(t, body, `"id":"good","ok":true`)
	doc, err := db.GetDocument(t.Context(), "bad")
	require.NoError(t, err)
	assert.Nil(t, doc)
}
