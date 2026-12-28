package port

import (
	"errors"

	"github.com/goydb/goydb/pkg/model"
)

var ErrNotFound = errors.New("resource not found")
var ErrConflict = errors.New("rev doesn't match for update")

// ErrAlreadyWritten is returned when a replicated document is written more than
// once in the same transaction.
var ErrAlreadyWritten = errors.New("document was already written in this transaction")

type DatabaseEngine interface {
	Stats() (stats model.DatabaseStats, err error)
	ReadTransaction(fn func(tx EngineReadTransaction) error) error
	WriteTransaction(logger Logger, fn func(tx EngineWriteTransaction) error) error
	Compact() error
	Close() error
	// Delete closes the engine and permanently removes all files backing it.
	Delete() error
	// Sync forces any buffered writes to stable storage immediately, backing
	// POST /{db}/_ensure_full_commit. A no-op for engines that are already
	// fully durable on every commit (e.g. bbolt).
	Sync() error
}

// KeyWithSeq should return a new key based on the given
// key and a sequence. The function may return a new key or new
// data. If the returned data is nil, the original data is used.
type KeyWithSeq func(key, value []byte, seq uint64) (newKey []byte, newValue []byte)

type EngineWriteTransaction interface {
	EnsureBucket(bucket []byte)
	DeleteBucket(bucket []byte)
	Put(bucket, k, v []byte)
	// PutWithSequence will get the next sequence for the bucket
	// and then call the fn func using the passed key and seq to
	// generate the final key
	PutWithSequence(bucket, k, v []byte, fn KeyWithSeq)
	// PutWithReusedSequence will perform the same operation as
	// PutWithSequence but reused the generated sequence for
	// PutWithSequence
	PutWithReusedSequence(bucket, k, v []byte, fn KeyWithSeq)
	Delete(bucket, k []byte)
	EngineReadTransaction
}

type EngineReadTransaction interface {
	BucketStats(bucket []byte) *model.IndexStats
	Cursor(bucket []byte) EngineCursor
	Get(bucket, key []byte) ([]byte, error)
	Sequence(bucket []byte) uint64
}

type EngineCursor interface {
	First() (key []byte, value []byte)
	Last() (key []byte, value []byte)
	Next() (key []byte, value []byte)
	Prev() (key []byte, value []byte)
	Seek(seek []byte) (key []byte, value []byte)
}
