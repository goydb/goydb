package storage

import (
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testPurge(t *testing.T, db port.Database) {
	ctx := t.Context()
	put := func(id string) (rev, digest string) {
		t.Helper()
		_, err := db.PutDocument(ctx, &model.Document{ID: id, Data: map[string]interface{}{}})
		require.NoError(t, err)
		att := &model.Attachment{Filename: "a", Reader: io.NopCloser(strings.NewReader("content"))}
		rev, err = db.PutAttachment(ctx, id, att)
		require.NoError(t, err)
		return rev, att.Digest
	}
	exists := func(digest string) bool {
		rd, err := db.AttachmentReader(digest)
		if err == nil {
			_ = rd.Close()
		}
		return err == nil
	}

	revA, digest := put("a")
	revB, _ := put("b")
	tombstone, err := db.DeleteDocument(ctx, "b", revB)
	require.NoError(t, err)
	purged, err := db.Purge(ctx, map[string][]string{"b": {tombstone.Rev}})
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"b": {tombstone.Rev}}, purged)
	assert.True(t, exists(digest), "still used by a")

	// purging several documents that share the content
	revC, _ := put("c")
	purged, err = db.Purge(ctx, map[string][]string{"a": {revA}, "c": {revC}})
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"a": {revA}, "c": {revC}}, purged)
	assert.False(t, exists(digest))

	docs, _, err := db.Changes(ctx, &model.ChangesOptions{})
	require.NoError(t, err)
	assert.Empty(t, docs)

	// uploading the content again works
	put("a")
	assert.True(t, exists(digest))
}

func TestPurge(t *testing.T) {
	_, db := newTestDB(t)
	testPurge(t, db)
}

// Purging must not remove content that is uploaded at the same time.
func TestPurge_ConcurrentUpload(t *testing.T) {
	_, db := newTestDB(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b"} {
		_, err := db.PutDocument(ctx, &model.Document{ID: id, Data: map[string]interface{}{}})
		require.NoError(t, err)
	}
	upload := func(id string) string {
		rev, err := db.PutAttachment(ctx, id, &model.Attachment{Filename: "a", Reader: io.NopCloser(strings.NewReader("content"))})
		assert.NoError(t, err)
		return rev
	}
	for range 30 {
		rev := upload("a")
		var wg sync.WaitGroup
		wg.Go(func() { upload("b") })
		wg.Go(func() {
			_, err := db.Purge(ctx, map[string][]string{"a": {rev}})
			assert.NoError(t, err)
		})
		wg.Wait()

		att, err := db.GetAttachment(ctx, "b", "a")
		require.NoError(t, err)
		require.NoError(t, att.Reader.Close())
		doc, err := db.GetDocument(ctx, "b")
		require.NoError(t, err)
		_, err = db.Purge(ctx, map[string][]string{"b": {doc.Rev}})
		require.NoError(t, err)
		for _, id := range []string{"a", "b"} {
			_, err := db.PutDocument(ctx, &model.Document{ID: id, Data: map[string]interface{}{}})
			require.NoError(t, err)
		}
	}
}
