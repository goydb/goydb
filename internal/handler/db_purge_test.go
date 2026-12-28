package handler

import (
	"strings"
	"testing"

	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func putRevision(t *testing.T, db port.Database, id string, deleted bool, revs ...string) {
	t.Helper()
	ids := make([]interface{}, len(revs))
	for i, rev := range revs {
		ids[i] = strings.SplitN(rev, "-", 2)[1]
	}
	require.NoError(t, db.PutDocumentForReplication(t.Context(), &model.Document{
		ID: id, Rev: revs[0], Deleted: deleted,
		Data: map[string]interface{}{
			"type":       "purge",
			"from":       revs[0],
			"_revisions": map[string]interface{}{"start": float64(len(revs)), "ids": ids},
		},
	}))
}

func TestPurge_Basic(t *testing.T) {
	s, c, cleanup := setupRevsDiffTest(t)
	defer cleanup()

	db, err := s.CreateDatabase(t.Context(), "testdb")
	require.NoError(t, err)
	putRevision(t, db, "doc1", false, "1-abc")
	putRevision(t, db, "doc2", false, "2-ghi", "1-def")

	result, err := c.DB("testdb").Purge(t.Context(), map[string][]string{
		"doc1": {"1-abc"},
		"doc2": {"1-def", "2-ghi"},
	})
	require.NoError(t, err)

	purged, _ := result["purged"].(map[string]interface{})
	require.Len(t, purged, 2)
	doc1, _ := purged["doc1"].([]interface{})
	assert.Equal(t, []interface{}{"1-abc"}, doc1)
	doc2, _ := purged["doc2"].([]interface{})
	assert.Equal(t, []interface{}{"2-ghi"}, doc2, "1-def is not a leaf")
}

func TestPurgedInfosLimit_Get(t *testing.T) {
	s, c, cleanup := setupRevsDiffTest(t)
	defer cleanup()

	_, err := s.CreateDatabase(t.Context(), "testdb")
	require.NoError(t, err)

	limit, err := c.DB("testdb").GetPurgedInfosLimit(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1000, limit)
}

func TestPurgedInfosLimit_Put(t *testing.T) {
	s, c, cleanup := setupRevsDiffTest(t)
	defer cleanup()

	_, err := s.CreateDatabase(t.Context(), "testdb")
	require.NoError(t, err)

	err = c.DB("testdb").SetPurgedInfosLimit(t.Context(), 500)
	require.NoError(t, err)
}
