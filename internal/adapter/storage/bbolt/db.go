package bbolt

import (
	"bytes"
	"errors"
	"os"
	"sync"
	"sync/atomic"

	"github.com/goydb/goydb/internal/adapter/index"
	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
	"go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"
)

var _ port.DatabaseEngine = (*DB)(nil)

type DB struct {
	path string
	// db is replaced by Compact
	db atomic.Pointer[bbolt.DB]
	// commitMu is held while changing the database file: when applying the
	// writes of a transaction and during the whole compaction. Otherwise
	// writes that are committed while compacting would be lost.
	commitMu sync.Mutex
}

func Open(path string) (*DB, error) {
	db, err := bbolt.Open(path, 0666, nil)
	if err != nil {
		return nil, err
	}
	d := &DB{path: path}
	d.db.Store(db)
	return d, nil
}

func (db *DB) Close() error {
	db.commitMu.Lock()
	defer db.commitMu.Unlock()
	return db.db.Load().Close()
}

// view runs fn in a read transaction. If the database was just closed by
// Compact it waits for the replacement.
func (db *DB) view(fn func(btx *bbolt.Tx) error) error {
	for {
		current := db.db.Load()
		started := false
		err := current.View(func(btx *bbolt.Tx) error {
			started = true
			return fn(btx)
		})
		if started || !errors.Is(err, berrors.ErrDatabaseNotOpen) {
			return err
		}

		db.commitMu.Lock()
		replaced := db.db.Load() != current
		db.commitMu.Unlock()
		if !replaced {
			return err // closed for good
		}
	}
}

// Delete closes the database and removes its backing file.
func (db *DB) Delete() error {
	if err := db.Close(); err != nil {
		return err
	}
	return os.Remove(db.path)
}

// Sync is a no-op: every bbolt Update transaction already fsyncs before
// returning, so there is nothing additional to force to stable storage.
func (db *DB) Sync() error {
	return nil
}

func (db *DB) ReadTransaction(fn func(tx port.EngineReadTransaction) error) error {
	return db.view(func(btx *bbolt.Tx) error {
		return fn(NewReadTransaction(btx))
	})
}

// WriteTransaction executes the given function in a read transaction
// that collects all database updates into an operation log that will
// be executed at the end of the transaction execution as one transaction.
// This method is designed to allow more concurrent write transactions due
// to less time spend waiting between the different write operations.
// If no writes are made, the update transaction is omitted.
func (db *DB) WriteTransaction(logger port.Logger, fn func(tx port.EngineWriteTransaction) error) error {
	var wtx *WriteTransaction
	err := db.view(func(btx *bbolt.Tx) error {
		wtx = NewWriteTransaction(btx, logger)
		return fn(wtx)
	})
	if err != nil {
		return err
	}

	// only attempt the update transaction if there is something to do
	if len(wtx.opLog) > 0 {
		db.commitMu.Lock()
		defer db.commitMu.Unlock()
		return db.db.Load().Update(func(btx *bbolt.Tx) error {
			return wtx.Commit(btx)
		})
	}

	return nil
}

// Compact rewrites the database into a new file that replaces the current one.
// Reads continue meanwhile, commits have to wait.
func (db *DB) Compact() error {
	db.commitMu.Lock()
	defer db.commitMu.Unlock()

	src := db.db.Load()
	srcPath := src.Path()
	tmpPath := srcPath + ".compact.tmp"

	// Remove leftovers of an interrupted compaction.
	if err := os.Remove(tmpPath); err != nil && !os.IsNotExist(err) {
		return err
	}

	// Phase 1: compact into temp file
	dst, err := bbolt.Open(tmpPath, 0666, nil)
	if err != nil {
		return err
	}
	if err := bbolt.Compact(dst, src, 0); err != nil {
		_ = dst.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}

	// Phase 2: swap (brief window where src is closed)
	if err := src.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	renameErr := os.Rename(tmpPath, srcPath)
	if renameErr != nil {
		_ = os.Remove(tmpPath)
	}
	// Reopen in any case, if the rename failed it's still the original.
	reopened, err := bbolt.Open(srcPath, 0666, nil)
	if err != nil {
		return errors.Join(renameErr, err)
	}
	db.db.Store(reopened)
	return renameErr
}

func (db *DB) Stats() (stats model.DatabaseStats, err error) {
	fi, err := os.Stat(db.path)
	if err != nil {
		return stats, err
	}
	stats.FileSize = uint64(fi.Size())
	err = db.view(func(tx *bbolt.Tx) error {
		return tx.ForEach(func(name []byte, b *bbolt.Bucket) error {
			s := b.Stats()
			// only take the doc count from the docs bucket
			if bytes.Equal(name, model.DocsBucket) {
				stats.DocCount += uint64(s.KeyN)
			}
			// if deleted index
			if bytes.Equal(name, []byte(index.DeletedIndexName)) {
				stats.DocCount -= uint64(s.KeyN)
				stats.DocDelCount = uint64(s.KeyN)
			}

			// accumulate all numbers to have accurate database statistics
			stats.Alloc += uint64(s.BranchAlloc + s.LeafAlloc)
			stats.InUse += uint64(s.BranchInuse + s.LeafInuse)
			return nil
		})
	})

	// Subtract _local/* docs — CouchDB never counts them in doc_count.
	// Must be done in a separate View since tx.ForEach cannot open cursors.
	err2 := db.view(func(tx *bbolt.Tx) error {
		b := tx.Bucket(model.DocsBucket)
		if b == nil {
			return nil
		}
		prefix := []byte(model.LocalDocPrefix)
		cursor := b.Cursor()
		for k, _ := cursor.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = cursor.Next() {
			if stats.DocCount > 0 {
				stats.DocCount--
			}
		}
		return nil
	})
	if err == nil {
		err = err2
	}
	return
}
