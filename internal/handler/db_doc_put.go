package handler

import (
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"strings"

	"github.com/goydb/goydb/internal/adapter/storage"
	"github.com/goydb/goydb/pkg/model"
)

type DBDocPut struct {
	Base
}

func (s *DBDocPut) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close() //nolint:errcheck

	db := Database{Base: s.Base}.Do(w, r)
	if db == nil {
		return
	}

	session, ok := Authenticator{Base: s.Base}.DB(w, r, db)
	if !ok {
		return
	}

	mediaType, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	body := io.Reader(r.Body)
	var parts *multipart.Reader
	if mediaType == "multipart/related" {
		// The first part is the document, the others are attachments.
		parts = multipart.NewReader(r.Body, params["boundary"])
		part, err := parts.NextPart()
		if err != nil {
			WriteError(w, http.StatusBadRequest, "multipart: missing JSON part: "+err.Error())
			return
		}
		body = part
	}
	bodyBytes, err := io.ReadAll(body)
	if err != nil {
		WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	if CheckMaxDocumentSize(w, s.Config, int64(len(bodyBytes))) {
		return
	}

	var doc map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &doc); err != nil {
		WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	if doc == nil {
		WriteError(w, http.StatusBadRequest, "document must be a JSON object")
		return
	}

	query := r.URL.Query()
	batch := query.Get("batch") == "ok"
	newEdits := query.Get("new_edits") != "false"

	docID := resolveDocID(doc, r)
	if docID == "" {
		WriteError(w, http.StatusBadRequest, "missing _id")
		return
	}

	// Check per-DB doc count for genuinely new documents (no _rev, newEdits=true, not _deleted).
	_, hasRev := doc["_rev"]
	if newEdits && !hasRev && !isTruthy(doc["_deleted"]) {
		if CheckMaxDocsPerDB(w, s.Config, r.Context(), db, 1) {
			return
		}
	}

	if CheckMaxDBSize(w, s.Config, r.Context(), db) {
		return
	}

	attachments, cleanup, err := s.readAttachments(doc, parts)
	defer cleanup()
	if errors.Is(err, ErrLimitExceeded) {
		WriteError(w, http.StatusRequestEntityTooLarge, "attachment_too_large")
		return
	}
	if pathErr := (*fs.PathError)(nil); errors.As(err, &pathErr) {
		WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err != nil {
		WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	mdoc := &model.Document{
		ID:          docID,
		Data:        doc,
		Deleted:     isTruthy(doc["_deleted"]),
		Attachments: attachments,
	}

	// Hash plaintext passwords in _users docs before validation and storage.
	if newEdits && !mdoc.Deleted {
		if err := hashUserPassword(db.Name(), mdoc); err != nil {
			WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	// Run validate_doc_update for non-local docs.
	if !isLocalDoc(docID) {
		var oldDoc *model.Document
		if existing, err := db.GetDocument(r.Context(), docID); err == nil && existing != nil && !existing.Deleted {
			oldDoc = existing
		}
		var validateErr error
		if newEdits {
			validateErr = ValidateDocUpdate(r.Context(), db, s.Logger, mdoc, oldDoc, session)
		} else {
			validateErr = ValidateDocUpdateForReplication(r.Context(), db, s.Logger, mdoc, oldDoc, session, s.Config)
		}
		if writeValidationError(w, validateErr) {
			return
		}
	}

	var rev string
	if !newEdits {
		// new_edits=false: store with the supplied rev (replication mode).
		if r, _ := doc["_rev"].(string); r != "" {
			mdoc.Rev = r
		}
		err = db.PutDocumentForReplication(r.Context(), mdoc)
		rev = mdoc.Rev
	} else {
		rev, err = db.PutDocument(r.Context(), mdoc)
	}
	if errors.Is(err, storage.ErrConflict) {
		WriteError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}

	status := http.StatusCreated
	if batch {
		status = http.StatusAccepted
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]interface{}{ // nolint: errcheck
		"ok":  true,
		"id":  docID,
		"rev": rev,
	})
}

// readAttachments returns the attachments of the document. Their content is
// either part of the document as base64 or follows in the remaining parts of a
// multipart request. It is removed from doc, so that only the metadata remains.
//
// The parts are buffered in temporary files, because the document has to be
// written together with its attachments. The returned function removes them and
// is never nil.
func (s *DBDocPut) readAttachments(doc map[string]interface{}, parts *multipart.Reader) (atts map[string]*model.Attachment, cleanup func(), err error) {
	var files []*os.File
	cleanup = func() {
		for _, f := range files {
			_ = f.Close()
			_ = os.Remove(f.Name()) //nolint:forbidigo // not a name from the request
		}
	}
	limit := configInt64(s.Config, "couchdb", "max_attachment_size")

	rawAtts, _ := doc["_attachments"].(map[string]interface{})
	if len(rawAtts) == 0 && parts == nil {
		return nil, cleanup, nil
	}
	atts = model.ParseAttachments(rawAtts)
	follows := make(map[string]bool)
	for name, att := range atts {
		raw := rawAtts[name].(map[string]interface{})
		if isTruthy(raw["follows"]) {
			follows[name] = true
		}
		if _, ok := raw["data"]; ok {
			// Check it here to tell invalid requests from other errors.
			content := io.Reader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(att.Data)))
			if att.Encoding == "gzip" {
				if content, err = gzip.NewReader(content); err != nil {
					return nil, cleanup, fmt.Errorf("bad gzip in attachment %s: %w", name, err)
				}
			}
			_, err := io.Copy(io.Discard, newLimitedReadCloser(io.NopCloser(content), limit))
			if errors.Is(err, ErrLimitExceeded) {
				return nil, cleanup, err
			}
			if err != nil {
				return nil, cleanup, fmt.Errorf("bad base64 in attachment %s: %w", name, err)
			}
			if att.Data == "" { // an empty attachment is valid
				att.Reader = io.NopCloser(strings.NewReader(""))
			}
		}
		delete(raw, "data")
		delete(raw, "follows")
	}

	for parts != nil {
		part, err := parts.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, cleanup, fmt.Errorf("multipart: %w", err)
		}
		name := filenameFromPart(part)
		if name == "" {
			return nil, cleanup, errors.New("multipart: attachment without filename")
		}
		att, ok := atts[name]
		if !ok {
			att = &model.Attachment{Encoding: part.Header.Get("Content-Encoding")}
			atts[name] = att
		}
		if att.ContentType == "" {
			att.ContentType = part.Header.Get("Content-Type")
		}

		content := io.Reader(part)
		if att.Encoding == "gzip" {
			if content, err = gzip.NewReader(part); err != nil {
				return nil, cleanup, fmt.Errorf("bad gzip in attachment %s: %w", name, err)
			}
			att.Encoding = ""
		}
		f, err := os.CreateTemp("", "goydb-att-*") //nolint:forbidigo // not a name from the request
		if err != nil {
			return nil, cleanup, err
		}
		files = append(files, f)
		if _, err := io.Copy(f, newLimitedReadCloser(io.NopCloser(content), limit)); err != nil {
			return nil, cleanup, fmt.Errorf("attachment %s: %w", name, err)
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, cleanup, err
		}
		att.Data = ""
		att.Reader = f
		delete(follows, name)
	}
	for name := range follows {
		return nil, cleanup, fmt.Errorf("content of attachment %s is missing", name)
	}
	return atts, cleanup, nil
}

// resolveDocID extracts the document ID from the URL path variable (authoritative)
// or falls back to the JSON body _id field.
func resolveDocID(doc map[string]interface{}, r *http.Request) string {
	if id, ok := pathVarOk(r, "docid"); ok {
		if strings.Contains(r.URL.Path, "/_design/") {
			return string(model.DesignDocPrefix) + id
		} else if strings.Contains(r.URL.Path, "/_local/") {
			return "_local/" + id
		}
		return id
	}
	if id, ok := doc["_id"].(string); ok && id != "" {
		return id
	}
	return ""
}

// filenameFromPart parses Content-Disposition to extract the filename parameter.
func filenameFromPart(p *multipart.Part) string {
	_, params, _ := mime.ParseMediaType(p.Header.Get("Content-Disposition"))
	return params["filename"]
}

// isTruthy returns true when v is the boolean true or the string "true".
func isTruthy(v interface{}) bool {
	switch val := v.(type) {
	case bool:
		return val
	case string:
		return val == "true"
	}
	return false
}
