package bbolt

import (
	"bytes"
	"context"
	"fmt"

	"github.com/goydb/goydb/pkg/port"
	"go.etcd.io/bbolt"
)

var _ port.EngineWriteTransaction = (*WriteTransaction)(nil)

type opCode int

const (
	opEnsureBucket opCode = iota
	opDeleteBucket
	opPut
	opPutWithSequence
	opPutWithReusedSequence
	opDelete
)

type op struct {
	code             opCode
	arg1, arg2, arg3 []byte
	keyWithSeq       port.KeyWithSeq
}

// WriteTransaction will store all write operations
// in a log an execute them all at once in a transaction.
// The aim is to unblock write transactions to the database
// by packing the transactions into a log.
type WriteTransaction struct {
	seq    uint64
	ReadTransaction
	opLog  []op
	logger port.Logger
}

func NewWriteTransaction(readTx *bbolt.Tx, logger port.Logger) *WriteTransaction {
	return &WriteTransaction{
		ReadTransaction: ReadTransaction{
			tx: readTx,
		},
		logger: logger,
	}
}

func (t *WriteTransaction) EnsureBucket(bucket []byte) {
	t.opLog = append(t.opLog, op{
		code: opEnsureBucket,
		arg1: bytes.Clone(bucket),
	})
}

func (t *WriteTransaction) DeleteBucket(bucket []byte) {
	t.opLog = append(t.opLog, op{
		code: opDeleteBucket,
		arg1: bytes.Clone(bucket),
	})
}

// Queued slices are copied: keys/values from a bbolt cursor point into the
// memory map and are invalid after the next write or remap, but ops are
// only replayed in Commit.
func (t *WriteTransaction) Put(bucket, k, v []byte) {
	t.opLog = append(t.opLog, op{
		code: opPut,
		arg1: bytes.Clone(bucket),
		arg2: bytes.Clone(k),
		arg3: bytes.Clone(v),
	})
}

func (t *WriteTransaction) PutWithSequence(bucket, k, v []byte, fn port.KeyWithSeq) {
	t.opLog = append(t.opLog, op{
		code:       opPutWithSequence,
		arg1:       bytes.Clone(bucket),
		arg2:       bytes.Clone(k),
		arg3:       bytes.Clone(v),
		keyWithSeq: fn,
	})
}

func (t *WriteTransaction) PutWithReusedSequence(bucket, k, v []byte, fn port.KeyWithSeq) {
	t.opLog = append(t.opLog, op{
		code:       opPutWithReusedSequence,
		arg1:       bytes.Clone(bucket),
		arg2:       bytes.Clone(k),
		arg3:       bytes.Clone(v),
		keyWithSeq: fn,
	})
}

func (t *WriteTransaction) Delete(bucket, k []byte) {
	t.opLog = append(t.opLog, op{
		code: opDelete,
		arg1: bytes.Clone(bucket),
		arg2: bytes.Clone(k),
	})
}

func (t *WriteTransaction) Commit(tx *bbolt.Tx) error {
	for _, op := range t.opLog {
		var err error
		switch op.code {
		case opEnsureBucket:
			t.logger.Debugf(context.Background(), "bbolt operation", "op", "ensure_bucket", "bucket", string(op.arg1))
			_, err = tx.CreateBucketIfNotExists(op.arg1)
		case opDeleteBucket:
			t.logger.Debugf(context.Background(), "bbolt operation", "op", "delete_bucket", "bucket", string(op.arg1))
			err = tx.DeleteBucket(op.arg1)
		case opPut:
			t.logger.Debugf(context.Background(), "bbolt operation", "op", "put", "key", string(op.arg2), "size", len(op.arg3), "bucket", string(op.arg1))
			b := tx.Bucket(op.arg1)
			if b == nil {
				return fmt.Errorf("failed to put %q to bucket %q: no bucket", string(op.arg2), string(op.arg1))
			}
			err = b.Put(op.arg2, op.arg3)
		case opPutWithSequence, opPutWithReusedSequence:
			b := tx.Bucket(op.arg1)
			if b == nil {
				return fmt.Errorf("failed to put %q to bucket %q: no bucket", string(op.arg2), string(op.arg1))
			}
			if op.code == opPutWithSequence {
				t.seq, err = b.NextSequence()
			}
			if err == nil {
				nk, nv := op.keyWithSeq(op.arg2, op.arg3, t.seq)
				if nk == nil { // key not changed
					nk = op.arg2
				}
				if nv == nil { // value not changed
					nv = op.arg3
				}
				t.logger.Debugf(context.Background(), "bbolt operation", "op", "put_with_seq", "key", string(nk), "size", len(nv), "bucket", string(op.arg1))
				err = b.Put(nk, nv)
			}
		case opDelete:
			b := tx.Bucket(op.arg1)
			if b != nil {
				t.logger.Debugf(context.Background(), "bbolt operation", "op", "delete", "key", string(op.arg2), "bucket", string(op.arg1))
				err = b.Delete(op.arg2)
			}
		default:
			panic(fmt.Errorf("invalid opcode: %d", op.code))
		}
		if err != nil {
			return err
		}
	}
	return nil
}
