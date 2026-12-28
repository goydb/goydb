package storage

import (
	"context"
	"testing"

	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// conflictDB returns a database with the document "d" that has the conflicting
// revisions 2-bbb (winner) and 2-aaa, both based on 1-x.
func conflictDB(t *testing.T) *Database {
	t.Helper()
	s, cleanup := openStorage(t)
	t.Cleanup(cleanup)
	db, err := s.CreateDatabase(t.Context(), "conflicts")
	require.NoError(t, err)
	d := db.(*Database)
	putLeaf(t, d, "2-bbb", false, "bbb", "x")
	putLeaf(t, d, "2-aaa", false, "aaa", "x")
	return d
}

func putLeaf(t *testing.T, db *Database, rev string, deleted bool, ids ...interface{}) {
	t.Helper()
	require.NoError(t, db.PutDocumentForReplication(context.Background(), &model.Document{
		ID: "d", Rev: rev, Deleted: deleted,
		Data: map[string]interface{}{
			"from":       rev,
			"_revisions": map[string]interface{}{"start": float64(len(ids)), "ids": ids},
		},
	}))
}

func TestConflict_DeletingWinnerRevealsOther(t *testing.T) {
	db := conflictDB(t)
	ctx := t.Context()

	tombstone, err := db.DeleteDocument(ctx, "d", "2-bbb")
	require.NoError(t, err)

	doc, err := db.GetDocument(ctx, "d")
	require.NoError(t, err)
	assert.Equal(t, "2-aaa", doc.Rev)
	assert.False(t, doc.Deleted)
	assert.Equal(t, "2-aaa", doc.Data["from"])
	assert.NotContains(t, doc.Data, "_conflicts", "deleted leaves are no conflicts")
	assert.True(t, doc.HasRevision(tombstone.Rev), "the deleted branch is still known")

	changes, pending, err := db.Changes(ctx, &model.ChangesOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, changes, 1)
	assert.Zero(t, pending)
	assert.False(t, changes[0].Deleted)

	// The document is gone after deleting the remaining revision too.
	_, err = db.DeleteDocument(ctx, "d", "2-aaa")
	require.NoError(t, err)
	doc, err = db.GetDocument(ctx, "d")
	require.NoError(t, err)
	assert.True(t, doc.Deleted)
	leaves, err := db.GetLeaves(ctx, "d")
	require.NoError(t, err)
	assert.Len(t, leaves, 2)
}

func TestConflict_DeletingLoserKeepsWinner(t *testing.T) {
	db := conflictDB(t)
	_, err := db.DeleteDocument(t.Context(), "d", "2-aaa")
	require.NoError(t, err)
	doc, err := db.GetDocument(t.Context(), "d")
	require.NoError(t, err)
	assert.Equal(t, "2-bbb", doc.Rev, "the tombstone has a higher generation but must not win")
	assert.NotContains(t, doc.Data, "_conflicts")
}

func TestConflict_ReplicatedTombstoneDoesNotWin(t *testing.T) {
	db := conflictDB(t)
	putLeaf(t, db, "3-zzz", true, "zzz", "bbb", "x")
	doc, err := db.GetDocument(t.Context(), "d")
	require.NoError(t, err)
	assert.Equal(t, "2-aaa", doc.Rev)
	assert.False(t, doc.Deleted)
}

func TestConflict_UpdateAndDeleteInOneTransaction(t *testing.T) {
	db := conflictDB(t)
	ctx := t.Context()
	require.NoError(t, db.Transaction(ctx, func(tx port.DatabaseTx) error {
		rev, err := tx.PutDocument(ctx, &model.Document{ID: "d", Rev: "2-bbb", Data: map[string]interface{}{}})
		if err != nil {
			return err
		}
		_, err = tx.DeleteDocument(ctx, "d", rev)
		return err
	}))
	doc, err := db.GetDocument(ctx, "d")
	require.NoError(t, err)
	assert.Equal(t, "2-aaa", doc.Rev)
}

// A losing leaf doesn't change the document, but has to be announced.
func TestConflict_LosingLeafAppearsInChanges(t *testing.T) {
	db := conflictDB(t)
	ctx := t.Context()
	since, err := db.latestChangeSeq()
	require.NoError(t, err)
	putLeaf(t, db, "2-000", false, "000", "x")

	changes, _, err := db.Changes(ctx, &model.ChangesOptions{Since: since, Limit: 10})
	require.NoError(t, err)
	require.Len(t, changes, 1)
	assert.Equal(t, "2-bbb", changes[0].Rev)
}

// Revisions of the other branch are known, but they are no ancestors.
func TestConflict_HistoryContainsOnlyAncestors(t *testing.T) {
	db := conflictDB(t)
	ctx := t.Context()
	rev, err := db.PutDocument(ctx, &model.Document{ID: "d", Rev: "2-bbb", Data: map[string]interface{}{}})
	require.NoError(t, err)
	doc, err := db.GetDocument(ctx, "d")
	require.NoError(t, err)
	assert.Equal(t, []string{rev, "2-bbb", "1-x"}, doc.RevHistory)
	assert.True(t, doc.HasRevision("2-aaa"))
}
