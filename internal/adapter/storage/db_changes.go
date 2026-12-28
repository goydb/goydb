package storage

import (
	"context"
	"encoding/binary"
	"strconv"
	"time"

	"github.com/goydb/goydb/internal/adapter/index"
	"github.com/goydb/goydb/pkg/model"
)

// Changes returns the documents changed after options.Since and the number of
// changes that remain after them. For since=now and the longpoll feed it waits
// until there is a change, options.Timeout elapsed or ctx is done.
func (d *Database) Changes(ctx context.Context, options *model.ChangesOptions) ([]*model.Document, int, error) {
	wait := options.SinceNow() || (options.Feed == "longpoll" && options.Limit != 0)
	if !wait {
		return d.readChanges(ctx, options)
	}

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	changed, err := d.subscribe(subCtx)
	if err != nil {
		return nil, 0, err
	}
	timeout := time.NewTimer(options.Timeout)
	defer timeout.Stop()

	if options.SinceNow() {
		// Resume exactly after whatever exists at this moment.
		options.Since, err = d.latestChangeSeq()
		if err != nil {
			return nil, 0, err
		}
	}

	for {
		docs, pending, err := d.readChanges(ctx, options)
		if err != nil || len(docs) > 0 {
			return docs, pending, err
		}
		// A wake-up doesn't imply a change after since: notifications are
		// asynchronous and may belong to an earlier write.
		select {
		case <-changed:
		case <-timeout.C:
			return nil, 0, nil
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
}

// readChanges reads the changes that are currently available.
func (d *Database) readChanges(ctx context.Context, options *model.ChangesOptions) ([]*model.Document, int, error) {
	var pending int
	var docs []*model.Document

	since, _ := strconv.ParseUint(options.Since, 10, 64)
	limit := options.Limit
	if limit == 0 {
		limit = 1000 // default
	}

	err := d.rawTx(func(tx *Transaction) error {
		cursor := tx.Cursor([]byte(index.ChangesIndexName))
		if cursor == nil {
			return nil
		}

		var k, v []byte
		next := cursor.Next
		if options.Descending {
			k, v = cursor.Last()
			next = cursor.Prev
		} else {
			// Seek lands on the first key >= since+1. The entry of since
			// itself may not exist anymore if the document was updated.
			sinceKey := make([]byte, 8)
			binary.BigEndian.PutUint64(sinceKey, since+1)
			k, v = cursor.Seek(sinceKey)
		}

		for ; k != nil && binary.BigEndian.Uint64(k) > since; k, v = next() {
			if len(docs) >= limit {
				pending++
				continue
			}
			doc, err := tx.GetDocument(ctx, string(v))
			if err != nil || doc == nil {
				continue // skip documents that can't be found
			}
			docs = append(docs, doc)
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return docs, pending, nil
}

// latestChangeSeq returns the current high-water mark of the changes index,
// i.e. the sequence of the most recent document change, or "" if the
// database has no changes yet.
func (d *Database) latestChangeSeq() (string, error) {
	var seq string
	err := d.rawTx(func(tx *Transaction) error {
		cursor := tx.Cursor([]byte(index.ChangesIndexName))
		if cursor == nil {
			return nil
		}
		if k, _ := cursor.Last(); k != nil {
			seq = strconv.FormatUint(binary.BigEndian.Uint64(k), 10)
		}
		return nil
	})
	return seq, err
}

// seqGreater reports whether a is a strictly greater sequence than b.
// Sequences are decimal-string-encoded uint64s; an empty string is treated
// as 0.
func seqGreater(a, b string) bool {
	if a == "" {
		return false
	}
	av, _ := strconv.ParseUint(a, 10, 64)
	bv, _ := strconv.ParseUint(b, 10, 64)
	return av > bv
}

// WaitForChange blocks until the database has at least one document change
// with a sequence greater than since, then returns the new sequence to
// resume from. If since is "" it returns as soon as there is any change at
// all. It blocks until ctx is cancelled or a qualifying change occurs; ctx
// cancellation returns ctx.Err().
func (d *Database) WaitForChange(ctx context.Context, since string) (string, error) {
	if since == "" {
		since = "0"
	}

	// Subscribe first, otherwise a change between the check and the
	// subscription would be missed.
	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	changed, err := d.subscribe(subCtx)
	if err != nil {
		return "", err
	}

	for {
		latest, err := d.latestChangeSeq()
		if err != nil {
			return "", err
		}
		if seqGreater(latest, since) {
			return latest, nil
		}

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-changed:
		}
	}
}
