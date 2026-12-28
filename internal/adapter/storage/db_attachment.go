package storage

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/goydb/goydb/internal/datadir"
	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
	"gopkg.in/mgo.v2/bson"
)

const AttachmentDir = "attachments"

// digestHex strips an optional "md5-" prefix and returns the raw hex string.
func digestHex(digest string) string {
	return strings.TrimPrefix(digest, "md5-")
}

// validDigest reports whether digest has the format that goydb creates.
func validDigest(digest string) bool {
	h := digestHex(digest)
	return len(h) == 2*md5.Size && strings.Trim(h, "0123456789abcdef") == ""
}

// blobName returns the name of a content-addressed blob within the attachment
// directory.
func blobName(digest string) (string, error) {
	if !validDigest(digest) {
		return "", ErrNotFound
	}
	h := digestHex(digest)
	return filepath.Join(h[0:2], h[2:4], h[4:]), nil
}

// attachments returns the directory of the attachments.
func (d *Database) attachments() datadir.Dir {
	return datadir.Dir(filepath.Join(string(d.databaseDir), AttachmentDir))
}

// AttachmentReader opens the blob file for the given MD5 hex digest.
func (d *Database) AttachmentReader(digest string) (io.ReadCloser, error) {
	name, err := blobName(digest)
	if err != nil {
		return nil, err
	}
	root, err := d.attachments().Open()
	if err != nil {
		return nil, err
	}
	defer root.Close() //nolint:errcheck
	return root.Open(name)
}

// removeBlob deletes the blob file for the given digest.
func (d *Database) removeBlob(digest string) error {
	name, err := blobName(digest)
	if err != nil {
		return err
	}
	root, err := d.attachments().Open()
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck
	return root.Remove(name)
}

// ---------------------------------------------------------------------------
// Ref-count helpers (operate on a bbolt write transaction via the engine tx).
// ---------------------------------------------------------------------------

func encodeRef(n int64) []byte {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], uint64(n))
	return b[:]
}

func decodeRef(b []byte) int64 {
	if len(b) < 8 {
		return 0
	}
	return int64(binary.LittleEndian.Uint64(b))
}

func readAttRef(tx port.EngineReadTransaction, digest string) (int64, error) {
	data, err := tx.Get(model.AttRefsBucket, []byte(digestHex(digest)))
	if err == port.ErrNotFound {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return decodeRef(data), nil
}

// incAttRef increments the reference count for digest by 1.
func incAttRef(tx port.EngineWriteTransaction, digest string) error {
	count, err := readAttRef(tx, digest)
	if err != nil {
		return err
	}
	tx.Put(model.AttRefsBucket, []byte(digestHex(digest)), encodeRef(count+1))
	return nil
}

// decAttRef decrements the reference count for digest and returns the new
// count.  When the count reaches 0 the bucket entry is deleted (caller is
// responsible for removing the blob file after the transaction commits).
func decAttRef(tx port.EngineWriteTransaction, digest string) (int64, error) {
	count, err := readAttRef(tx, digest)
	if err != nil {
		return 0, err
	}
	newCount := count - 1
	if newCount <= 0 {
		newCount = 0
		tx.Delete(model.AttRefsBucket, []byte(digestHex(digest)))
	} else {
		tx.Put(model.AttRefsBucket, []byte(digestHex(digest)), encodeRef(newCount))
	}
	return newCount, nil
}

// ---------------------------------------------------------------------------
// Database attachment operations.
// ---------------------------------------------------------------------------

// stagedBlob is attachment content that isn't at its final location yet.
type stagedBlob struct {
	root   *os.Root
	name   string
	digest string
	length int64
}

// stageBlob writes content to a temporary file. The caller has to discard it.
func (d *Database) stageBlob(content io.Reader) (*stagedBlob, error) {
	root, err := d.attachments().Create()
	if err != nil {
		return nil, err
	}
	b := &stagedBlob{root: root, name: filepath.Join("tmp", "att-"+rand.Text())}
	if err := b.write(content); err != nil {
		b.discard()
		return nil, err
	}
	return b, nil
}

func (b *stagedBlob) write(content io.Reader) error {
	if err := b.root.MkdirAll("tmp", 0755); err != nil {
		return err
	}
	f, err := b.root.OpenFile(b.name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	sum := md5.New()
	b.length, err = io.Copy(f, io.TeeReader(content, sum))
	b.digest = hex.EncodeToString(sum.Sum(nil))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// discard removes the temporary file, if the blob hasn't been published.
func (b *stagedBlob) discard() {
	_ = b.root.Remove(b.name)
	_ = b.root.Close()
}

// publish moves the blob to its content-addressed location. This has to happen
// in the transaction that stores the reference to it, otherwise Purge could
// remove it in between.
func (b *stagedBlob) publish() error {
	name, err := blobName(b.digest)
	if err != nil {
		return err
	}
	if err := b.root.MkdirAll(filepath.Dir(name), 0755); err != nil {
		return err
	}
	return b.root.Rename(b.name, name)
}

// storeBlob writes content to its content-addressed location.
func (d *Database) storeBlob(content io.Reader) (digest string, length int64, err error) {
	b, err := d.stageBlob(content)
	if err != nil {
		return "", 0, err
	}
	defer b.discard()
	return b.digest, b.length, b.publish()
}

func (d *Database) PutAttachment(ctx context.Context, docID string, att *model.Attachment) (string, error) {
	defer func(rd io.Closer) { _ = rd.Close() }(att.Reader)

	// Store the content first, a slow client must not block other writes.
	blob, err := d.stageBlob(att.Reader)
	if err != nil {
		return "", err
	}
	defer blob.discard()
	att.Digest = blob.digest
	att.Length = blob.length
	att.Reader = nil
	att.Stub = true

	// Update ref counts and document in a single transaction.
	var oldDigestToClean string
	var rev string
	err = d.Transaction(ctx, func(tx port.DatabaseTx) error {
		doc, err := tx.GetDocument(ctx, docID)
		if err != nil {
			return err
		}
		if doc == nil {
			return ErrNotFound
		}

		if err := blob.publish(); err != nil {
			return err
		}

		// Increment ref count for the new blob.
		if err := incAttRef(tx, att.Digest); err != nil {
			return err
		}

		// Decrement ref count for the blob being replaced, if any.
		if existing, ok := doc.Attachments[att.Filename]; ok && existing.Digest != att.Digest && validDigest(existing.Digest) {
			count, err := decAttRef(tx, existing.Digest)
			if err != nil {
				return err
			}
			if count == 0 {
				oldDigestToClean = existing.Digest
			}
		}

		if doc.Attachments == nil {
			doc.Attachments = make(map[string]*model.Attachment)
		}
		doc.Attachments[att.Filename] = att

		if att.ExpectedRev != "" {
			doc.Rev = att.ExpectedRev
		}

		rev, err = tx.PutDocument(ctx, doc)
		return err
	})
	if err != nil {
		return "", err
	}

	// Post-commit: remove the old blob if its ref count hit 0.
	if oldDigestToClean != "" {
		_ = d.removeBlob(oldDigestToClean)
	}

	return rev, nil
}

func (d *Database) DeleteAttachment(ctx context.Context, docID, name, clientRev string) (string, error) {
	var rev string
	var blobToRemove string
	err := d.Transaction(ctx, func(tx port.DatabaseTx) error {
		doc, err := tx.GetDocument(ctx, docID)
		if err != nil {
			return err
		}
		if doc == nil {
			return ErrNotFound
		}

		att, ok := doc.Attachments[name]
		if !ok {
			return ErrNotFound
		}

		// Decrement ref count; record digest for post-commit cleanup if it hits 0.
		if validDigest(att.Digest) {
			count, err := decAttRef(tx, att.Digest)
			if err != nil {
				return err
			}
			if count == 0 {
				blobToRemove = att.Digest
			}
		}

		delete(doc.Attachments, name)

		if clientRev != "" {
			doc.Rev = clientRev
		}

		rev, err = tx.PutDocument(ctx, doc)
		return err
	})
	if err != nil {
		return "", err
	}

	// Post-commit: remove the blob file if no references remain.
	if blobToRemove != "" {
		_ = d.removeBlob(blobToRemove)
	}

	return rev, nil
}

func (d *Database) GetAttachment(ctx context.Context, docID, name string) (*model.Attachment, error) {
	var attachment *model.Attachment
	err := d.ReadTransaction(ctx, func(tx port.DatabaseReadTx) error {
		doc, err := tx.GetDocument(ctx, docID)
		if err != nil {
			return err
		}
		if doc == nil {
			return ErrNotFound
		}

		var ok bool
		attachment, ok = doc.Attachments[name]
		if !ok {
			return ErrNotFound
		}
		attachment.Reader, err = d.AttachmentReader(attachment.Digest)
		return err
	})
	if err != nil {
		return nil, err
	}

	return attachment, nil
}

// ---------------------------------------------------------------------------
// Migration: per-document path → content-addressed path.
// ---------------------------------------------------------------------------

type attEntry struct {
	docID   string
	attName string
	digest  string
}

// moveAttachments moves the files of the old layout.
func (d *Database) moveAttachments(entries []attEntry) error {
	root, err := d.attachments().Open()
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck

	for _, entry := range entries {
		oldName := filepath.Join(entry.docID, entry.attName)
		if _, err := root.Stat(oldName); err != nil {
			// Already migrated, never existed on disk, or not a valid name.
			continue
		}
		newName, err := blobName(entry.digest)
		if err != nil {
			return err
		}
		if err := root.MkdirAll(filepath.Dir(newName), 0755); err != nil {
			return err
		}
		// Rename atomically replaces the destination; safe even when
		// multiple entries share the same digest (same content).
		_ = root.Rename(oldName, newName)
	}
	return nil
}

// migrateAttachments moves existing attachment blobs from the old layout
// ({dbdir}/attachments/{docID}/{filename}) to the content-addressed layout
// ({dbdir}/attachments/{digest[0:2]}/{digest[2:4]}/{digest[4:]}) and builds
// the initial att_refs reference counts.  A sentinel key "_scheme"="digest"
// prevents the migration from running more than once.
func (d *Database) migrateAttachments(ctx context.Context) error {
	// Fast path: check sentinel.
	var needsMigration bool
	_ = d.db.ReadTransaction(func(tx port.EngineReadTransaction) error {
		v, err := tx.Get(model.AttRefsBucket, []byte("_scheme"))
		if err != nil || string(v) != "digest" {
			needsMigration = true
		}
		return nil
	})
	if !needsMigration {
		return nil
	}

	// Collect all attachment metadata from stored documents.
	var entries []attEntry
	err := d.db.ReadTransaction(func(tx port.EngineReadTransaction) error {
		cursor := tx.Cursor(model.DocsBucket)
		for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
			var doc model.Document
			if err := bson.Unmarshal(v, &doc); err != nil {
				continue
			}
			for name, att := range doc.Attachments {
				if att == nil || !validDigest(att.Digest) {
					continue
				}
				entries = append(entries, attEntry{
					docID:   string(k),
					attName: name,
					digest:  att.Digest,
				})
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	// Move files from the old path to the digest path.
	if err := d.moveAttachments(entries); err != nil {
		return err
	}

	// Count references per digest, then write att_refs and the sentinel in a
	// single transaction.
	digestCounts := make(map[string]int64)
	for _, entry := range entries {
		digestCounts[digestHex(entry.digest)]++
	}

	return d.rawTx(func(tx *Transaction) error {
		for h, count := range digestCounts {
			tx.Put(model.AttRefsBucket, []byte(h), encodeRef(count))
		}
		tx.Put(model.AttRefsBucket, []byte("_scheme"), []byte("digest"))
		return nil
	})
}
