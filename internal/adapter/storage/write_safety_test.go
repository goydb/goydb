package storage

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestDB(t *testing.T) (*Storage, port.Database) {
	t.Helper()
	s, cleanup := openStorage(t)
	t.Cleanup(cleanup)
	db, err := s.CreateDatabase(t.Context(), "testdb")
	require.NoError(t, err)
	return s, db
}

// Of several concurrent updates based on the same revision exactly one may win.
func TestConcurrentUpdates_SameRevOnlyOneWins(t *testing.T) {
	_, db := newTestDB(t)
	ctx := t.Context()
	rev, err := db.PutDocument(ctx, &model.Document{ID: "doc", Data: map[string]interface{}{"n": 0}})
	require.NoError(t, err)

	for round := 0; round < 10; round++ {
		var wins atomic.Int32
		var winner atomic.Value
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, err := db.PutDocument(ctx, &model.Document{ID: "doc", Rev: rev, Data: map[string]interface{}{"n": i, "round": round}})
				if err == nil {
					wins.Add(1)
					winner.Store(r)
					return
				}
				assert.ErrorIs(t, err, port.ErrConflict)
			}()
		}
		wg.Wait()
		require.EqualValues(t, 1, wins.Load(), "round %d", round)
		rev = winner.Load().(string)
	}
}

func TestCompact_KeepsConcurrentWrites(t *testing.T) {
	_, db := newTestDB(t)
	ctx := t.Context()
	for i := 0; i < 200; i++ {
		_, err := db.PutDocument(ctx, &model.Document{ID: fmt.Sprintf("seed%d", i), Data: map[string]interface{}{"p": string(bytes.Repeat([]byte("x"), 4096))}})
		require.NoError(t, err)
	}
	done := make(chan struct{})
	var written []string
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			id := fmt.Sprintf("live%d", i)
			if _, err := db.PutDocument(ctx, &model.Document{ID: id, Data: map[string]interface{}{}}); err == nil {
				written = append(written, id)
			}
		}
	}()
	for i := 0; i < 10; i++ {
		require.NoError(t, db.Compact(ctx))
	}
	<-done
	assert.Len(t, written, 200, "writes must not fail during compaction")
	for _, id := range written {
		doc, err := db.GetDocument(ctx, id)
		require.NoError(t, err)
		assert.NotNil(t, doc, "acknowledged write %s lost by compaction", id)
	}
}

func TestIndices_ConcurrentDesignDocAndWrites(t *testing.T) {
	_, db := newTestDB(t)
	ctx := t.Context()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			_, err := db.PutDocument(ctx, &model.Document{ID: fmt.Sprintf("_design/d%d", i), Data: map[string]interface{}{
				"mango_indexes": map[string]interface{}{"idx": map[string]interface{}{"fields": []interface{}{"a"}}},
			}})
			assert.NoError(t, err)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 5000; i++ {
			for range db.Indices() { //nolint:revive
			}
		}
	}()
	wg.Wait()
}

func TestCreateDatabase_ExistingDoesNotHang(t *testing.T) {
	s, _ := newTestDB(t)
	done := make(chan error, 1)
	go func() {
		_, err := s.CreateDatabase(context.Background(), "testdb")
		done <- err
	}()
	select {
	case err := <-done:
		assert.Error(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("creating an existing database blocks forever while holding the storage lock")
	}
}

func TestReplicatedDocWithoutRev(t *testing.T) {
	_, db := newTestDB(t)
	assert.NotPanics(t, func() {
		assert.Error(t, db.PutDocumentForReplication(t.Context(), &model.Document{ID: "x", Data: map[string]interface{}{}}))
	})
}

func TestReplication_AncestorDoesNotBecomeConflict(t *testing.T) {
	_, db := newTestDB(t)
	ctx := t.Context()
	rev1, err := db.PutDocument(ctx, &model.Document{ID: "d", Data: map[string]interface{}{"v": 1}})
	require.NoError(t, err)
	rev2, err := db.PutDocument(ctx, &model.Document{ID: "d", Rev: rev1, Data: map[string]interface{}{"v": 2}})
	require.NoError(t, err)
	require.NoError(t, db.PutDocumentForReplication(ctx, &model.Document{ID: "d", Rev: rev1, Data: map[string]interface{}{"v": 1}}))
	leaves, err := db.GetLeaves(ctx, "d")
	require.NoError(t, err)
	require.Len(t, leaves, 1)
	assert.Equal(t, rev2, leaves[0].Rev)
}

func TestTransaction_SuccessiveWritesKeepIndicesConsistent(t *testing.T) {
	s, cleanup := openStorage(t)
	defer cleanup()
	ctx := t.Context()
	db, err := s.CreateDatabase(ctx, "successive")
	require.NoError(t, err)

	require.NoError(t, db.Transaction(ctx, func(tx port.DatabaseTx) error {
		rev, err := tx.PutDocument(ctx, &model.Document{ID: "d", Data: map[string]interface{}{"n": 1}})
		if err != nil {
			return err
		}
		rev, err = tx.PutDocument(ctx, &model.Document{ID: "d", Rev: rev, Data: map[string]interface{}{"n": 2}})
		if err != nil {
			return err
		}
		_, err = tx.DeleteDocument(ctx, "d", rev)
		return err
	}))

	changes, pending, err := db.Changes(ctx, &model.ChangesOptions{Limit: 10})
	require.NoError(t, err)
	assert.Len(t, changes, 1)
	assert.Zero(t, pending)
	leaves, err := db.GetLeaves(ctx, "d")
	require.NoError(t, err)
	require.Len(t, leaves, 1)
	assert.True(t, leaves[0].Deleted)
	assert.Len(t, leaves[0].RevHistory, 3)
}

func TestCreateDatabase_RejectsPathSeparators(t *testing.T) {
	s, cleanup := openStorage(t)
	defer cleanup()
	for _, name := range []string{"", "..", "../escape", "a/b", "with.dot"} {
		_, err := s.CreateDatabase(t.Context(), name)
		assert.ErrorIs(t, err, ErrInvalidDatabaseName, name)
	}
}

func TestTransaction_DuplicateIDConflicts(t *testing.T) {
	_, db := newTestDB(t)
	ctx := t.Context()
	require.NoError(t, db.Transaction(ctx, func(tx port.DatabaseTx) error {
		_, err := tx.PutDocument(ctx, &model.Document{ID: "d", Data: map[string]interface{}{"v": 1}})
		require.NoError(t, err)
		_, err = tx.PutDocument(ctx, &model.Document{ID: "d", Data: map[string]interface{}{"v": 2}})
		assert.ErrorIs(t, err, port.ErrConflict)
		err = tx.PutDocumentForReplication(ctx, &model.Document{ID: "d", Rev: "1-a", Data: map[string]interface{}{}})
		assert.ErrorIs(t, err, port.ErrAlreadyWritten)
		return nil
	}))
}

func TestAttachments_SharedDigestSurvivesDelete(t *testing.T) {
	_, db := newTestDB(t)
	ctx := t.Context()
	data := base64.StdEncoding.EncodeToString([]byte("same"))
	require.NoError(t, db.PutDocumentForReplication(ctx, &model.Document{ID: "d", Rev: "1-a", Data: map[string]interface{}{},
		Attachments: map[string]*model.Attachment{
			"a": {Filename: "a", ContentType: "text/plain", Data: data},
			"b": {Filename: "b", ContentType: "text/plain", Data: data},
		}}))
	_, err := db.DeleteAttachment(ctx, "d", "a", "1-a")
	require.NoError(t, err)
	att, err := db.GetAttachment(ctx, "d", "b")
	require.NoError(t, err, "blob still referenced by b was deleted")
	b, err := io.ReadAll(att.Reader)
	require.NoError(t, err)
	_ = att.Reader.Close()
	assert.Equal(t, "same", string(b))
}

func TestAllDocs_SkipCountsOnlyVisibleDocs(t *testing.T) {
	_, db := newTestDB(t)
	ctx := t.Context()
	for _, id := range []string{"_local/cp", "a", "b", "c"} {
		_, err := db.PutDocument(ctx, &model.Document{ID: id, Data: map[string]interface{}{}})
		require.NoError(t, err)
	}
	docs, _, err := db.AllDocs(ctx, port.AllDocsQuery{Skip: 1, Limit: 1, SkipLocal: true})
	require.NoError(t, err)
	require.Len(t, docs, 1)
	assert.Equal(t, "b", docs[0].ID)
}

func TestChanges_DescendingReturnsNewest(t *testing.T) {
	_, db := newTestDB(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b", "c"} {
		_, err := db.PutDocument(ctx, &model.Document{ID: id, Data: map[string]interface{}{}})
		require.NoError(t, err)
	}
	docs, _, err := db.Changes(ctx, &model.ChangesOptions{Descending: true, Limit: 1})
	require.NoError(t, err)
	require.Len(t, docs, 1)
	assert.Equal(t, "c", docs[0].ID)
}
