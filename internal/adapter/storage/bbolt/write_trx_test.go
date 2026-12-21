package bbolt

import (
	"path/filepath"
	"testing"

	"github.com/goydb/goydb/pkg/port"
	bb "go.etcd.io/bbolt"
)

// Keys read from a cursor must stay valid when queued and replayed after
// other writes in the same transaction.
func TestPutCopiesCursorKeys(t *testing.T) {
	db, err := bb.Open(filepath.Join(t.TempDir(), "x.db"), 0o600, &bb.Options{InitialMmapSize: 1 << 16})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	bucket := []byte("b")
	if err := db.Update(func(tx *bb.Tx) error {
		b, _ := tx.CreateBucket(bucket)
		for i := 0; i < 50; i++ {
			if err := b.Put([]byte{byte(i)}, []byte("v")); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	err = db.Update(func(btx *bb.Tx) error {
		wt := NewWriteTransaction(btx, nopLogger{})
		var _ port.EngineWriteTransaction = wt
		c := btx.Bucket(bucket).Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			wt.Put(bucket, k, make([]byte, 4096)) // k aliases the mmap
		}
		return wt.Commit(btx)
	})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	_ = db.View(func(tx *bb.Tx) error { n = tx.Bucket(bucket).Stats().KeyN; return nil })
	if n != 50 {
		t.Fatalf("want 50 keys, got %d", n)
	}
}
