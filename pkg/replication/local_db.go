package replication

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
)

// LocalDB adapts a port.Storage/port.Database to the port.ReplicationPeer interface.
type LocalDB struct {
	Storage port.Storage
	DBName  string
}

var (
	_ port.ReplicationPeer = (*LocalDB)(nil)
	_ port.ChangeWaiter    = (*LocalDB)(nil)
)

func (l *LocalDB) db(ctx context.Context) (port.Database, error) {
	return l.Storage.Database(ctx, l.DBName)
}

func (l *LocalDB) Head(ctx context.Context) error {
	_, err := l.db(ctx)
	return err
}

func (l *LocalDB) GetDBInfo(ctx context.Context) (*model.DBInfo, error) {
	db, err := l.db(ctx)
	if err != nil {
		return nil, err
	}

	seq, err := db.Sequence(ctx)
	if err != nil {
		return nil, err
	}

	return &model.DBInfo{
		DBName:    l.DBName,
		UpdateSeq: seq,
	}, nil
}

func (l *LocalDB) GetLocalDoc(ctx context.Context, docID string) (*model.Document, error) {
	db, err := l.db(ctx)
	if err != nil {
		return nil, err
	}

	fullID := string(model.LocalDocPrefix) + docID
	doc, err := db.GetDocument(ctx, fullID)
	if err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, fmt.Errorf("local doc %q not found", docID)
	}
	return doc, nil
}

func (l *LocalDB) PutLocalDoc(ctx context.Context, doc *model.Document) error {
	db, err := l.db(ctx)
	if err != nil {
		return err
	}

	_, err = db.PutDocument(ctx, doc)
	return err
}

func (l *LocalDB) GetChanges(ctx context.Context, since string, limit int) (*model.ChangesResponse, error) {
	db, err := l.db(ctx)
	if err != nil {
		return nil, err
	}

	// Use db.Changes() which iterates the changes index in sequence order.
	// This is critical: iterating the docs bucket (alphabetical by docID) causes
	// documents to be skipped when batching because LastSeq from an alphabetically
	// ordered batch doesn't represent a contiguous sequence boundary.
	//
	// Changes keys and LocalSeq are both 1-based (matching the auto-increment
	// sequence from PutWithSequence).  db.Changes() handles since="0" and ""
	// by starting from the first entry, and for any other value it Seek(since)+Next()
	// to return changes AFTER that sequence — no adjustment needed here.
	opts := &model.ChangesOptions{
		Since:   since,
		Limit:   limit,
		Timeout: time.Millisecond,
	}
	docs, pending, err := db.Changes(ctx, opts)
	if err != nil {
		return nil, err
	}

	resp := &model.ChangesResponse{
		Pending: pending,
	}

	var lastSeq uint64
	for _, doc := range docs {
		cr := model.ChangeResult{
			Seq:     strconv.FormatUint(doc.LocalSeq, 10),
			ID:      doc.ID,
			Deleted: doc.Deleted,
			Changes: []model.ChangeRev{{Rev: doc.Rev}},
			Doc:     doc,
		}
		// Announce conflicting revisions too, like style=all_docs.
		leaves, err := db.GetLeaves(ctx, doc.ID)
		if err != nil {
			return nil, err
		}
		for _, leaf := range leaves {
			if leaf.Rev != doc.Rev {
				cr.Changes = append(cr.Changes, model.ChangeRev{Rev: leaf.Rev})
			}
		}
		resp.Results = append(resp.Results, cr)

		if doc.LocalSeq > lastSeq {
			lastSeq = doc.LocalSeq
		}
	}

	if lastSeq > 0 {
		resp.LastSeq = strconv.FormatUint(lastSeq, 10)
	} else {
		resp.LastSeq = since
	}

	return resp, nil
}

func (l *LocalDB) RevsDiff(ctx context.Context, revs map[string][]string) (map[string]*model.RevsDiffResult, error) {
	db, err := l.db(ctx)
	if err != nil {
		return nil, err
	}

	result := make(map[string]*model.RevsDiffResult)
	for docID, docRevs := range revs {
		doc, err := db.GetDocument(ctx, docID)
		if err != nil || doc == nil {
			result[docID] = &model.RevsDiffResult{Missing: docRevs}
			continue
		}

		var missing []string
		for _, rev := range docRevs {
			if !doc.HasRevision(rev) {
				missing = append(missing, rev)
			}
		}
		if len(missing) > 0 {
			result[docID] = &model.RevsDiffResult{Missing: missing}
		}
	}

	return result, nil
}

// GetDoc returns the first of the openRevs that exists, or the winning revision
// if there are none requested.
func (l *LocalDB) GetDoc(ctx context.Context, docID string, revs bool, openRevs []string) (*model.Document, error) {
	db, err := l.db(ctx)
	if err != nil {
		return nil, err
	}
	if len(openRevs) == 0 {
		openRevs = []string{""}
	}
	for _, rev := range openRevs {
		doc, err := getRevision(ctx, db, docID, rev, revs)
		if err != nil || doc != nil {
			return doc, err
		}
	}
	return nil, fmt.Errorf("document %q not found", docID)
}

// getRevision returns a leaf revision of the document prepared for replication,
// the winning one if rev is empty. It returns nil if there is no such leaf.
func getRevision(ctx context.Context, db port.Database, docID, rev string, revs bool) (*model.Document, error) {
	doc, err := db.GetDocument(ctx, docID)
	if err != nil || doc == nil {
		return nil, err
	}
	if rev != "" && rev != doc.Rev {
		doc, err = db.GetLeaf(ctx, docID, rev)
		if err != nil || doc == nil {
			return nil, err
		}
	}

	if doc.Data == nil {
		doc.Data = make(map[string]interface{})
	}
	doc.Data["_id"] = doc.ID
	doc.Data["_rev"] = doc.Rev
	delete(doc.Data, "_conflicts")
	delete(doc.Data, "_revisions")
	if revs {
		doc.Data["_revisions"] = doc.Revisions()
	}
	if len(doc.Attachments) > 0 {
		doc.Data["_attachments"] = doc.Attachments
	}

	// Inline attachment blobs as base64 so the replicator can carry the data
	// to the target without a separate request (CouchDB inline attachment format).
	for name, att := range doc.Attachments {
		if att == nil || att.Digest == "" {
			continue
		}
		reader, err := db.AttachmentReader(att.Digest)
		if err != nil {
			continue // blob missing; skip rather than failing the whole doc
		}
		data, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil {
			continue
		}
		attCopy := *att
		attCopy.Stub = false
		attCopy.Data = base64.StdEncoding.EncodeToString(data)
		doc.Attachments[name] = &attCopy
	}

	return doc, nil
}

// BulkGet fetches the requested revisions from local storage, including the
// content of attachments. Revisions that don't exist are skipped.
func (l *LocalDB) BulkGet(ctx context.Context, docs []port.BulkGetRequest) ([]*model.Document, error) {
	db, err := l.db(ctx)
	if err != nil {
		return nil, err
	}

	var result []*model.Document
	for _, req := range docs {
		revs := req.Revs
		if len(revs) == 0 {
			revs = []string{""}
		}
		for _, rev := range revs {
			doc, err := getRevision(ctx, db, req.ID, rev, true)
			if err != nil {
				return nil, err
			}
			if doc != nil {
				result = append(result, doc)
			}
		}
	}
	return result, nil
}

// EnsureFullCommit is a no-op for local storage: writes are durable
// immediately after the bbolt transaction commits.
func (l *LocalDB) EnsureFullCommit(ctx context.Context) error {
	return nil
}

func (l *LocalDB) BulkDocs(ctx context.Context, docs []*model.Document, newEdits bool) error {
	db, err := l.db(ctx)
	if err != nil {
		return err
	}

	if newEdits {
		return db.Transaction(ctx, func(tx port.DatabaseTx) error {
			for _, doc := range docs {
				if _, err := tx.PutDocument(ctx, doc); err != nil {
					return err
				}
			}
			return nil
		})
	}

	// A source may send several leaves of the same document, which can't be
	// written in a single transaction.
	for _, batch := range model.UniqueIDBatches(docs) {
		err := db.Transaction(ctx, func(tx port.DatabaseTx) error {
			for _, i := range batch {
				if err := tx.PutDocumentForReplication(ctx, docs[i]); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (l *LocalDB) CreateDB(ctx context.Context) error {
	_, err := l.Storage.CreateDatabase(ctx, l.DBName)
	return err
}

// WaitForChanges blocks until a document changes after since, the parent
// ctx is cancelled, or timeout elapses. A timeout expiring is reported as
// nil, not an error, matching port.ChangeWaiter's contract.
func (l *LocalDB) WaitForChanges(ctx context.Context, since string, timeout time.Duration) error {
	db, err := l.db(ctx)
	if err != nil {
		return err
	}

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	_, err = db.WaitForChange(waitCtx, since)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err() // parent cancellation: propagate
		}
		if waitCtx.Err() != nil {
			return nil // our own timeout: not an error
		}
		return err
	}
	return nil
}
