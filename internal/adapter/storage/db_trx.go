package storage

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/fxamacker/cbor/v2"
	"github.com/goydb/goydb/internal/adapter/index"
	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
	"gopkg.in/mgo.v2/bson"
)

var ErrNotFound = errors.New("resource not found")
var ErrConflict = fmt.Errorf("rev doesn't match for update: %w", port.ErrConflict)
var ErrUnknownDatabase = errors.New("unknown database")
var ErrUnknownEngine = errors.New("unknown storage engine")
var ErrDatabaseUnavailable = errors.New("database unavailable")
var ErrDatabaseExists = errors.New("database already exists")
var ErrInvalidDatabaseName = errors.New("invalid database name")
var ErrMissingRev = errors.New("replicated document has no valid _rev")

type Transaction struct {
	Database   *Database
	BucketName []byte
	port.EngineWriteTransaction

	// notifications accumulates documents written/deleted through this
	// transaction. Database.Transaction fires NotifyDocumentUpdate for each
	// of them once the transaction commits successfully, so every write path
	// that goes through port.DatabaseTx -- not just the top-level
	// *Database.PutDocument/PutDocumentForReplication/DeleteDocument
	// convenience methods -- notifies registered change listeners.
	notifications []*model.Document

	// written tracks the documents written by this transaction. The engines
	// don't make pending writes visible to reads, so without it a second write
	// of a document would be based on outdated state.
	written map[string]*writtenDoc
	// writtenIDs contains the keys of written in the order of the first write
	writtenIDs []string

	// attRefs contains the pending attachment reference counts, for the same
	// reason: several attachments may share a digest.
	attRefs map[string]int64
}

// writtenDoc describes the changes of a transaction to one document.
type writtenDoc struct {
	// committed is the document before the transaction, nil if there was none.
	committed *model.Document
	// current is the winning revision after the last write.
	current *model.Document
	// merged is set if the write changed the leaves in a way that rules out
	// another write in the same transaction.
	merged bool
	// reindex is set if the indices have to be updated.
	reindex bool
}

// markWritten records that current replaces previous, which is the result of
// currentDocument.
func (tx *Transaction) markWritten(previous, current *model.Document) *writtenDoc {
	w, ok := tx.written[current.ID]
	if !ok {
		w = &writtenDoc{committed: previous}
		if tx.written == nil {
			tx.written = make(map[string]*writtenDoc)
		}
		tx.written[current.ID] = w
		tx.writtenIDs = append(tx.writtenIDs, current.ID)
	}
	// Copy, since the caller may modify the document for the next write.
	c := *current
	c.Data = maps.Clone(current.Data)
	if c.Data == nil {
		c.Data = make(map[string]interface{})
	}
	c.Data["_id"] = c.ID
	c.Data["_rev"] = c.Rev
	w.current = &c
	return w
}

// currentDocument is like GetDocument but includes the writes of this
// transaction. It fails with ErrAlreadyWritten if the document can't be written
// again.
func (tx *Transaction) currentDocument(ctx context.Context, docID string) (*model.Document, error) {
	if w, ok := tx.written[docID]; ok {
		if w.merged {
			return nil, port.ErrAlreadyWritten
		}
		return w.current, nil
	}
	return tx.GetDocument(ctx, docID)
}

// updateIndices applies the changes of the transaction to the indices. This is
// done once per document at the end: indices look up the entries to replace in
// the committed state, so entries of intermediate revisions would remain.
func (tx *Transaction) updateIndices(ctx context.Context) error {
	for _, docID := range tx.writtenIDs {
		w := tx.written[docID]
		if !w.reindex {
			continue
		}
		for _, idx := range tx.Database.Indices() {
			if w.committed != nil {
				if err := idx.DocumentDeleted(ctx, tx, w.committed); err != nil {
					return err
				}
			}
			if err := idx.DocumentStored(ctx, tx, w.current); err != nil {
				return err
			}
		}
	}
	return nil
}

// addAttRef increments the reference count for digest by 1, taking previous
// increments of this transaction into account.
func (tx *Transaction) addAttRef(digest string) error {
	key := digestHex(digest)
	count, ok := tx.attRefs[key]
	if !ok {
		var err error
		count, err = readAttRef(tx, key)
		if err != nil {
			return err
		}
	}
	if tx.attRefs == nil {
		tx.attRefs = make(map[string]int64)
	}
	tx.attRefs[key] = count + 1
	tx.Put(model.AttRefsBucket, []byte(key), encodeRef(count+1))
	return nil
}

// trackNotify records doc to be announced via NotifyDocumentUpdate after the
// enclosing transaction commits.
func (tx *Transaction) trackNotify(doc *model.Document) {
	tx.notifications = append(tx.notifications, doc)
}

func (tx *Transaction) SetBucketName(bucketName []byte) {
	tx.BucketName = bucketName
}

func (tx *Transaction) bucket() []byte {
	if tx.BucketName != nil {
		return tx.BucketName
	} else {
		return model.DocsBucket
	}
}

func (tx *Transaction) GetRaw(ctx context.Context, key []byte, value interface{}) error {
	data, err := tx.Get(tx.bucket(), key)
	if err != nil {
		return err
	}

	err = bson.Unmarshal(data, value)
	if err != nil {
		return err
	}

	return nil
}

func (tx *Transaction) PutRaw(ctx context.Context, key []byte, raw interface{}) error {
	data, err := bson.Marshal(raw)
	if err != nil {
		return err
	}
	tx.Put(tx.bucket(), key, data)
	return nil
}

// leafKey encodes the composite key for a doc_leaves entry.
func leafKey(docID, rev string) []byte {
	k := make([]byte, len(docID)+1+len(rev))
	copy(k, docID)
	k[len(docID)] = 0
	copy(k[len(docID)+1:], rev)
	return k
}

// putLeaf serialises doc into the doc_leaves bucket.
func (tx *Transaction) putLeaf(doc *model.Document) error {
	data, err := bson.Marshal(doc)
	if err != nil {
		return err
	}
	tx.Put(model.DocLeavesBucket, leafKey(doc.ID, doc.Rev), data)
	return nil
}

// deleteLeaf removes a specific leaf entry (no-op if not present).
func (tx *Transaction) deleteLeaf(docID, rev string) {
	tx.Delete(model.DocLeavesBucket, leafKey(docID, rev))
}

// leafRevs returns all leaf revision strings for docID (prefix scan).
func (tx *Transaction) leafRevs(docID string) []string {
	prefix := append([]byte(docID), 0)
	cursor := tx.Cursor(model.DocLeavesBucket)
	var revs []string
	for k, _ := cursor.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = cursor.Next() {
		revs = append(revs, string(k[len(prefix):]))
	}
	return revs
}

// leaves returns the committed leaf revisions of docID and whether they are
// deleted.
func (tx *Transaction) leaves(docID string) (map[string]bool, error) {
	prefix := append([]byte(docID), 0)
	cursor := tx.Cursor(model.DocLeavesBucket)
	leaves := make(map[string]bool)
	for k, v := cursor.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = cursor.Next() {
		var leaf struct {
			Deleted bool `bson:"deleted"`
		}
		if err := bson.Unmarshal(v, &leaf); err != nil {
			return nil, err
		}
		leaves[string(k[len(prefix):])] = leaf.Deleted
	}
	return leaves, nil
}

// winnerAfterDelete returns the document that wins once oldDoc is replaced by
// the given tombstone: a remaining conflicting revision or the tombstone.
func (tx *Transaction) winnerAfterDelete(oldDoc, tombstone *model.Document) (*model.Document, error) {
	leaves, err := tx.leaves(tombstone.ID)
	if err != nil {
		return nil, err
	}
	if oldDoc != nil {
		delete(leaves, oldDoc.Rev)
	}
	if w, ok := tx.written[tombstone.ID]; ok && w.committed != nil {
		delete(leaves, w.committed.Rev) // replaced earlier in this transaction
	}
	leaves[tombstone.Rev] = true

	winner := model.WinningLeaf(leaves)
	if winner == tombstone.Rev {
		return tombstone, nil
	}
	return tx.getLeaf(tombstone.ID, winner)
}

// getLeaf deserialises a single leaf from the doc_leaves bucket.
func (tx *Transaction) getLeaf(docID, rev string) (*model.Document, error) {
	data, err := tx.Get(model.DocLeavesBucket, leafKey(docID, rev))
	if err != nil {
		return nil, err
	}
	var doc model.Document
	if err := bson.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

func (tx *Transaction) PutDocument(ctx context.Context, doc *model.Document) (rev string, err error) {
	defer func() {
		if err == nil {
			tx.trackNotify(doc)
		}
	}()

	// verify that the transaction is valid for update
	oldDoc, err := tx.currentDocument(ctx, doc.ID)
	if errors.Is(err, port.ErrAlreadyWritten) {
		return "", ErrConflict
	}
	if err != nil {
		return "", err
	}
	// CouchDB (couch_db:prep_and_validate_update) accepts a write that carries
	// no revision when the stored document is a tombstone: the new edit extends
	// the deleted leaf instead of conflicting. A write that does carry a
	// revision must still match.
	_, hasRev := doc.Revision()
	var recreateDeleted bool
	if oldDoc != nil { // find if there is already a document
		recreateDeleted = oldDoc.Deleted && !hasRev
		if !recreateDeleted && !oldDoc.ValidUpdateRevision(doc) {
			return "", ErrConflict
		}
	}

	if doc.IsLocalDoc() {
		// _local docs use a simple 0-N revision scheme (no content hash).
		// They don't participate in the changes feed, views, or replication
		// conflict resolution, so we skip indices, RevHistory, and doc_leaves.
		// Compute next revision from the stored document (oldDoc) when it exists,
		// because the incoming doc.Rev is typically empty (the handler doesn't set it).
		if oldDoc != nil {
			rev = oldDoc.NextLocalRevision()
		} else {
			rev = "0-1"
		}
		doc.Rev = rev

		err = tx.PutRaw(ctx, []byte(doc.ID), doc)
		if err != nil {
			return
		}
		tx.markWritten(oldDoc, doc)

		return
	}

	if err := tx.storeInlineAttachments(doc); err != nil {
		return "", err
	}

	// find next sequences (rev, changes)
	revSeq := doc.NextSequenceRevision()
	if recreateDeleted {
		// Re-creating a deleted document continues the generation count from
		// the tombstone, as CouchDB does; the incoming doc carries no rev.
		revSeq = oldDoc.NextSequenceRevision()
	}

	hash := md5.New()
	err = cbor.NewEncoder(hash).Encode(doc)
	if err != nil {
		return
	}
	rev = strconv.Itoa(revSeq) + "-" + hex.EncodeToString(hash.Sum(nil))
	doc.Rev = rev

	// Build revision history: prepend new rev, cap at 1000.
	oldHistory := []string{}
	if oldDoc != nil {
		if len(oldDoc.RevHistory) > 0 {
			oldHistory = oldDoc.RevHistory
		} else if oldDoc.Rev != "" {
			// Preserve the old rev for docs stored before RevHistory was introduced.
			oldHistory = []string{oldDoc.Rev}
		}
	}
	doc.RevHistory = append([]string{rev}, oldHistory...)
	if len(doc.RevHistory) > 1000 {
		doc.RevHistory = doc.RevHistory[:1000]
	}

	// Deleting a document reveals the best conflicting revision, if any.
	winner := doc
	if doc.Deleted {
		winner, err = tx.winnerAfterDelete(oldDoc, doc)
		if err != nil {
			return "", err
		}
	}

	err = tx.PutRaw(ctx, []byte(doc.ID), winner)
	if err != nil {
		return
	}

	// Maintain doc_leaves: remove old winner leaf, insert new winner leaf.
	if oldDoc != nil {
		tx.deleteLeaf(doc.ID, oldDoc.Rev)
	}
	_ = tx.putLeaf(doc) // non-critical; leaf is best-effort

	if doc.IsDesignDoc() {
		err = tx.Database.BuildDesignDocIndices(ctx, tx, winner, true)
		if err != nil {
			return
		}
	}

	written := tx.markWritten(oldDoc, winner)
	written.reindex = true
	written.merged = winner != doc

	return
}

func (tx *Transaction) GetDocument(ctx context.Context, docID string) (*model.Document, error) {
	var doc model.Document

	err := tx.GetRaw(ctx, []byte(docID), &doc)
	if err == port.ErrNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if doc.Data == nil {
		doc.Data = make(map[string]interface{})
	}
	doc.Data["_id"] = doc.ID
	doc.Data["_rev"] = doc.Rev
	if doc.Deleted {
		doc.Data["_deleted"] = true
	}
	if len(doc.Attachments) > 0 {
		doc.Data["_attachments"] = doc.Attachments
	}
	if !doc.IsLocalDoc() {
		err = index.LocalSeq(ctx, tx.EngineWriteTransaction, &doc)
		if err != nil {
			return nil, err
		}
	}

	// Populate _conflicts and the revisions known from conflicting branches.
	leafRevs := tx.leafRevs(doc.ID)
	if slices.Contains(leafRevs, doc.Rev) {
		var conflicts []string
		for _, leafRev := range leafRevs {
			if leafRev == doc.Rev {
				continue
			}
			doc.ConflictRevs = append(doc.ConflictRevs, leafRev)
			leaf, err := tx.getLeaf(doc.ID, leafRev)
			if err != nil {
				return nil, err
			}
			doc.ConflictRevs = append(doc.ConflictRevs, leaf.RevHistory...)
			if !leaf.Deleted {
				conflicts = append(conflicts, leafRev)
			}
		}
		if len(conflicts) > 0 {
			doc.Data["_conflicts"] = conflicts
		}
	}

	return &doc, nil
}

// storeInlineAttachments decodes the base64 content that attachments of doc may
// carry, writes the blobs to disk, updates the reference counts and replaces
// the inline entries with stubs.
func (tx *Transaction) storeInlineAttachments(doc *model.Document) error {
	found := false
	for name, att := range doc.Attachments {
		if att == nil || att.Data == "" {
			continue
		}
		found = true
		raw, err := base64.StdEncoding.DecodeString(att.Data)
		if err != nil {
			return fmt.Errorf("invalid base64 attachment data for %q: %w", name, err)
		}
		if att.Encoding == "gzip" {
			gr, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				return fmt.Errorf("gzip open for attachment %q: %w", name, err)
			}
			raw, err = io.ReadAll(gr)
			_ = gr.Close()
			if err != nil {
				return fmt.Errorf("gzip decompress attachment %q: %w", name, err)
			}
			att.Encoding = "" // store uncompressed; goydb has no gzip storage layer
		}
		// Compute content-addressed digest.
		sum := md5.New()
		sum.Write(raw)
		digest := hex.EncodeToString(sum.Sum(nil))
		// Write blob to the content-addressed filesystem location.
		if err := os.MkdirAll(tx.Database.blobDir(digest), 0755); err != nil {
			return fmt.Errorf("mkdir for attachment %q: %w", name, err)
		}
		blobDest := tx.Database.blobPath(digest)
		if _, statErr := os.Stat(blobDest); os.IsNotExist(statErr) {
			if err := os.WriteFile(blobDest, raw, 0644); err != nil {
				return fmt.Errorf("write attachment blob %q: %w", name, err)
			}
		}
		// Track the reference count within the transaction.
		if err := tx.addAttRef(digest); err != nil {
			return err
		}
		// Replace inline entry with a stub.
		att.Data = ""
		att.Digest = digest
		att.Length = int64(len(raw))
		att.Stub = true
	}
	if found && doc.Data != nil {
		doc.Data["_attachments"] = doc.Attachments // without the content
	}
	return nil
}

// PutDocumentForReplication stores a document preserving its existing revision.
// It skips conflict checks and does not generate a new revision, which is needed
// when replicating with new_edits=false.  Concurrent leaf revisions (conflicts)
// are tracked in the doc_leaves bucket; the CouchDB winning revision rule is
// applied to decide which revision is stored in the authoritative docs bucket.
func (tx *Transaction) PutDocumentForReplication(ctx context.Context, doc *model.Document) (err error) {
	defer func() {
		if err == nil {
			tx.trackNotify(doc)
		}
	}()

	rev, _ := doc.Revision()
	if gen, hash, ok := strings.Cut(rev, "-"); !ok || hash == "" {
		return ErrMissingRev
	} else if _, err := strconv.ParseUint(gen, 10, 31); err != nil {
		return ErrMissingRev
	}
	doc.Rev = rev

	oldDoc, err := tx.GetDocument(ctx, doc.ID)
	if err != nil {
		return err
	}
	// Nothing to do if the revision is already known. This includes ancestors:
	// storing them again would turn them into conflicting leaves.
	if oldDoc != nil && oldDoc.HasRevision(rev) {
		return nil
	}
	if _, ok := tx.written[doc.ID]; ok {
		return port.ErrAlreadyWritten
	}
	written := tx.markWritten(oldDoc, doc)
	written.merged = true

	// Build RevHistory from _revisions if the peer supplied it.
	if revsData, ok := doc.Data["_revisions"]; ok {
		if revsMap, ok := revsData.(map[string]interface{}); ok {
			start, _ := revsMap["start"].(float64)
			ids, _ := revsMap["ids"].([]interface{})
			history := make([]string, 0, len(ids))
			for i, id := range ids {
				if idStr, ok := id.(string); ok {
					seq := int64(start) - int64(i)
					history = append(history, fmt.Sprintf("%d-%s", seq, idStr))
				}
			}
			if len(history) > 1000 {
				history = history[:1000]
			}
			doc.RevHistory = history
		}
	}
	// Fallback: at minimum record the current rev so future PutDocument calls
	// can chain from it.
	if len(doc.RevHistory) == 0 && doc.Rev != "" {
		doc.RevHistory = []string{doc.Rev}
	}

	if err := tx.storeInlineAttachments(doc); err != nil {
		return err
	}

	// Build the leaf set in memory.
	// We read the committed state from the database and apply pending changes
	// manually, because the bbolt write transaction defers all writes to a
	// separate commit phase — writes are NOT visible to reads within the
	// same transaction.
	leafSet, err := tx.leaves(doc.ID)
	if err != nil {
		return err
	}

	// If the existing doc predates doc_leaves, retroactively add it as a leaf.
	if oldDoc != nil {
		if _, ok := leafSet[oldDoc.Rev]; !ok {
			leafSet[oldDoc.Rev] = oldDoc.Deleted
			_ = tx.putLeaf(oldDoc)
		}
	}

	// Add incoming doc as a new leaf.
	leafSet[doc.Rev] = doc.Deleted
	_ = tx.putLeaf(doc)

	// Remove any ancestor revisions that were previously leaves
	// (they now have a child, so they're no longer leaves).
	for _, ancestorRev := range doc.RevHistory[1:] {
		if _, ok := leafSet[ancestorRev]; ok {
			delete(leafSet, ancestorRev)
			tx.deleteLeaf(doc.ID, ancestorRev)
		}
	}

	// Recompute the winning revision across all known leaves (in-memory).
	winner := model.WinningLeaf(leafSet)

	// Determine the full Document for the winner.
	var winnerDoc *model.Document
	switch {
	case winner == doc.Rev:
		winnerDoc = doc
	case oldDoc != nil && winner == oldDoc.Rev:
		winnerDoc = oldDoc
	default:
		winnerDoc, err = tx.getLeaf(doc.ID, winner)
		if err != nil {
			return err
		}
	}

	// Even if the winner stays the same the document has to show up in the
	// changes feed again, otherwise the new leaf would never be replicated.
	written.current = winnerDoc
	written.reindex = true

	// Update the docs bucket only when the winner changes.
	currentWinnerRev := ""
	if oldDoc != nil {
		currentWinnerRev = oldDoc.Rev
	}
	if winner != currentWinnerRev {
		if err := tx.PutRaw(ctx, []byte(doc.ID), winnerDoc); err != nil {
			return err
		}
		if winnerDoc.IsDesignDoc() {
			if err := tx.Database.BuildDesignDocIndices(ctx, tx, winnerDoc, true); err != nil {
				return err
			}
		}
	}

	return nil
}

func (tx *Transaction) DeleteDocument(ctx context.Context, docID, rev string) (*model.Document, error) {
	// Get current winner from the docs bucket.
	oldDoc, err := tx.currentDocument(ctx, docID)
	if errors.Is(err, port.ErrAlreadyWritten) {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	if oldDoc == nil {
		return nil, ErrNotFound
	}

	// If rev matches the winning revision, delegate to PutDocument (existing
	// behavior). PutDocument tracks its own notification on success, so no
	// separate trackNotify call is needed here.
	if oldDoc.Rev == rev {
		doc := &model.Document{
			ID:      docID,
			Rev:     rev,
			Deleted: true,
		}
		_, err := tx.PutDocument(ctx, doc)
		if err != nil {
			return doc, err
		}
		return doc, nil
	}

	// Rev doesn't match the winner — check if it's a conflict leaf.
	leafRevs := tx.leafRevs(docID)
	isLeaf := false
	for _, lr := range leafRevs {
		if lr == rev {
			isLeaf = true
			break
		}
	}
	if !isLeaf {
		return nil, ErrConflict
	}

	// Get the leaf doc to preserve its RevHistory.
	leafDoc, err := tx.getLeaf(docID, rev)
	if err != nil {
		return nil, ErrConflict
	}

	// Build a tombstone for this conflict branch.
	tombstone := &model.Document{
		ID:      docID,
		Rev:     rev,
		Deleted: true,
	}

	// Generate a new tombstone revision (same hash logic as PutDocument).
	revSeq := tombstone.NextSequenceRevision()
	hash := md5.New()
	err = cbor.NewEncoder(hash).Encode(tombstone)
	if err != nil {
		return nil, err
	}
	newRev := strconv.Itoa(revSeq) + "-" + hex.EncodeToString(hash.Sum(nil))
	tombstone.Rev = newRev

	// Build revision history from the leaf's history.
	oldHistory := leafDoc.RevHistory
	if len(oldHistory) == 0 && rev != "" {
		oldHistory = []string{rev}
	}
	tombstone.RevHistory = append([]string{newRev}, oldHistory...)
	if len(tombstone.RevHistory) > 1000 {
		tombstone.RevHistory = tombstone.RevHistory[:1000]
	}

	if _, ok := tx.written[docID]; ok {
		return nil, ErrConflict
	}
	written := tx.markWritten(oldDoc, tombstone)
	written.merged = true

	// Update leaves: remove old rev, add tombstone.
	tx.deleteLeaf(docID, rev)
	_ = tx.putLeaf(tombstone)

	// Recompute the winner across all remaining leaves.
	// Re-read committed leaves and apply our pending mutations in memory.
	leafSet, err := tx.leaves(docID)
	if err != nil {
		return nil, err
	}
	// bbolt deferred writes: manually apply our pending changes.
	delete(leafSet, rev)
	leafSet[newRev] = true

	winner := model.WinningLeaf(leafSet)

	// Determine the full Document for the winner.
	var winnerDoc *model.Document
	switch winner {
	case newRev:
		winnerDoc = tombstone
	case oldDoc.Rev:
		winnerDoc = oldDoc
	default:
		winnerDoc, err = tx.getLeaf(docID, winner)
		if err != nil {
			return nil, err
		}
	}
	written.current = winnerDoc
	written.reindex = true

	// Update the docs bucket if the winner changed.
	if winner != oldDoc.Rev {
		if err := tx.PutRaw(ctx, []byte(docID), winnerDoc); err != nil {
			return nil, err
		}
		if winnerDoc.IsDesignDoc() {
			if err := tx.Database.BuildDesignDocIndices(ctx, tx, winnerDoc, true); err != nil {
				return nil, err
			}
		}
	}

	tx.trackNotify(tombstone)
	return tombstone, nil
}

// GetLeaves returns all current leaf revisions of a document
// (the winner plus any conflicting branches).
func (tx *Transaction) GetLeaves(ctx context.Context, docID string) ([]*model.Document, error) {
	revs := tx.leafRevs(docID)
	docs := make([]*model.Document, 0, len(revs))
	for _, rev := range revs {
		d, err := tx.getLeaf(docID, rev)
		if err != nil {
			return nil, err
		}
		docs = append(docs, d)
	}
	return docs, nil
}

// GetLeaf returns one specific leaf revision of a document.
// Returns (nil, nil) when the revision is not a known leaf.
func (tx *Transaction) GetLeaf(ctx context.Context, docID, rev string) (*model.Document, error) {
	d, err := tx.getLeaf(docID, rev)
	if err != nil {
		// Not found in leaves is not an error — return nil, nil.
		return nil, nil
	}
	return d, nil
}
