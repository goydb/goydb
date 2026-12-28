package storage

import (
	"context"
	"maps"
	"os"
	"slices"

	"github.com/goydb/goydb/pkg/model"
	"gopkg.in/mgo.v2/bson"
)

// Purge permanently removes leaf revisions, without leaving a tombstone, and
// returns the revisions that were removed for each of the requested documents.
// Revisions that don't exist or aren't leaves are ignored. A document is gone
// once its last leaf has been purged. The content of attachments is removed if
// no other revision uses it.
func (d *Database) Purge(ctx context.Context, revs map[string][]string) (map[string][]string, error) {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()

	var purged map[string][]string
	var blobs []string
	var docs []*model.Document
	err := d.rawTx(func(tx *Transaction) error {
		purged = make(map[string][]string, len(revs))
		digests := make(map[string]struct{})
		for _, docID := range slices.Sorted(maps.Keys(revs)) {
			removed, err := tx.purge(ctx, docID, revs[docID])
			if err != nil {
				return err
			}
			purged[docID] = make([]string, 0, len(removed))
			for _, leaf := range removed {
				purged[docID] = append(purged[docID], leaf.Rev)
				docs = append(docs, leaf)
				for _, att := range leaf.Attachments {
					if att != nil {
						digests[digestHex(att.Digest)] = struct{}{}
					}
				}
			}
		}
		if err := tx.updateIndices(ctx); err != nil {
			return err
		}
		var err error
		blobs, err = tx.releaseBlobs(digests, purged)
		return err
	})
	if err != nil {
		return nil, err
	}

	// Still holding the lock, so that no new document can refer to them.
	for _, digest := range blobs {
		if err := os.Remove(d.blobPath(digest)); err != nil && !os.IsNotExist(err) {
			d.logger.Warnf(ctx, "failed to remove purged attachment", "digest", digest, "error", err)
		}
	}
	for _, doc := range docs {
		d.NotifyDocumentUpdate(doc)
	}
	return purged, nil
}

// purge removes the given leaves of a document and returns them.
func (tx *Transaction) purge(ctx context.Context, docID string, revs []string) ([]*model.Document, error) {
	oldDoc, err := tx.GetDocument(ctx, docID)
	if err != nil || oldDoc == nil || oldDoc.IsLocalDoc() {
		return nil, err
	}
	leaves, err := tx.leaves(docID)
	if err != nil {
		return nil, err
	}
	if _, ok := leaves[oldDoc.Rev]; !ok { // stored before doc_leaves was introduced
		leaves[oldDoc.Rev] = oldDoc.Deleted
	}

	var removed []*model.Document
	for _, rev := range revs {
		if _, ok := leaves[rev]; !ok {
			continue
		}
		leaf := oldDoc
		if rev != oldDoc.Rev {
			leaf, err = tx.getLeaf(docID, rev)
			if err != nil {
				return nil, err
			}
		}
		removed = append(removed, leaf)
		delete(leaves, rev)
		tx.deleteLeaf(docID, rev)
	}
	if len(removed) == 0 {
		return nil, nil
	}

	if len(leaves) == 0 {
		tx.Delete(model.DocsBucket, []byte(docID))
		tx.markWritten(oldDoc, oldDoc)
		tx.written[docID].current = nil
		tx.written[docID].reindex = true
		return removed, nil
	}

	winner := oldDoc
	if rev := model.WinningLeaf(leaves); rev != oldDoc.Rev {
		winner, err = tx.getLeaf(docID, rev)
		if err != nil {
			return nil, err
		}
		if err := tx.PutRaw(ctx, []byte(docID), winner); err != nil {
			return nil, err
		}
		if winner.IsDesignDoc() {
			if err := tx.Database.BuildDesignDocIndices(ctx, tx, winner, true); err != nil {
				return nil, err
			}
		}
	}
	tx.markWritten(oldDoc, winner).reindex = true
	return removed, nil
}

// releaseBlobs returns the digests that no revision uses apart from the purged
// ones and removes their reference counts. The counts themselves can't be used
// to decide this, because they aren't decremented when a document is updated or
// deleted.
func (tx *Transaction) releaseBlobs(digests map[string]struct{}, purged map[string][]string) ([]string, error) {
	// only consider content that has been stored by this database
	for digest := range digests {
		count, err := readAttRef(tx, digest)
		if err != nil {
			return nil, err
		}
		if count == 0 {
			delete(digests, digest)
		}
	}

	// The removal of the purged revisions isn't visible yet. The winning
	// revisions are usually leaves too, except in old databases.
	for _, bucket := range [][]byte{model.DocLeavesBucket, model.DocsBucket} {
		cursor := tx.Cursor(bucket)
		for k, v := cursor.First(); k != nil && len(digests) > 0; k, v = cursor.Next() {
			var doc model.Document
			if err := bson.Unmarshal(v, &doc); err != nil {
				return nil, err
			}
			if slices.Contains(purged[doc.ID], doc.Rev) {
				continue
			}
			for _, att := range doc.Attachments {
				if att != nil {
					delete(digests, digestHex(att.Digest))
				}
			}
		}
	}

	unused := slices.Sorted(maps.Keys(digests))
	for _, digest := range unused {
		tx.Delete(model.AttRefsBucket, []byte(digest))
	}
	return unused, nil
}
