package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/goydb/goydb/internal/adapter/storage"
	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
)

type DBDocsBulk struct {
	Base
	Design bool
}

func (s *DBDocsBulk) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close() //nolint:errcheck

	db := Database{Base: s.Base}.Do(w, r)
	if db == nil {
		return
	}

	session, ok := Authenticator{Base: s.Base}.DB(w, r, db)
	if !ok {
		return
	}

	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Check total request body against max_http_request_size.
	httpLimit := configInt64(s.Config, "chttpd", "max_http_request_size")
	if httpLimit > 0 && int64(len(bodyBytes)) > httpLimit {
		WriteError(w, http.StatusRequestEntityTooLarge, "request_entity_too_large")
		return
	}

	var req BulkDocRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	for _, doc := range req.Docs {
		if doc == nil {
			WriteError(w, http.StatusBadRequest, "Document must be a JSON object")
			return
		}
	}

	// Check each document's size against max_document_size.
	docSizeLimit := configInt64(s.Config, "couchdb", "max_document_size")
	if docSizeLimit > 0 {
		for _, doc := range req.Docs {
			docBytes, err := json.Marshal(doc.Data)
			if err != nil {
				WriteError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if int64(len(docBytes)) > docSizeLimit {
				WriteError(w, http.StatusRequestEntityTooLarge, "document_too_large")
				return
			}
		}
	}

	newEdits := req.NewEdits == nil || *req.NewEdits

	// Count new docs in the batch (no Rev, not Deleted) and check max_docs_per_db.
	// Skip when new_edits=false (replication mode).
	if newEdits {
		var newCount int64
		for _, doc := range req.Docs {
			if doc.Rev == "" && !doc.Deleted {
				newCount++
			}
		}
		if newCount > 0 {
			if CheckMaxDocsPerDB(w, s.Config, r.Context(), db, newCount) {
				return
			}
		}
	}

	if CheckMaxDBSize(w, s.Config, r.Context(), db) {
		return
	}

	// Pre-validate all docs against VDU functions.
	vduSkip := make(map[int]bool)
	resp := make([]SimpleDocResponse, len(req.Docs))
	for i, doc := range req.Docs {
		// Hash plaintext passwords in _users docs before validation (normal edits only).
		if newEdits && !doc.Deleted {
			if err := hashUserPassword(db.Name(), doc); err != nil {
				resp[i].ID = doc.ID
				resp[i].Ok = false
				resp[i].Error, resp[i].Reason = "internal_server_error", err.Error()
				vduSkip[i] = true
				continue
			}
		}
		if isLocalDoc(doc.ID) {
			continue
		}
		var oldDoc *model.Document
		if doc.Rev != "" || doc.Deleted {
			if existing, err := db.GetDocument(r.Context(), doc.ID); err == nil && existing != nil && !existing.Deleted {
				oldDoc = existing
			}
		}
		var validateErr error
		if newEdits {
			validateErr = ValidateDocUpdate(r.Context(), db, s.Logger, doc, oldDoc, session)
		} else {
			validateErr = ValidateDocUpdateForReplication(r.Context(), db, s.Logger, doc, oldDoc, session, s.Config)
		}
		if validateErr != nil {
			resp[i].ID = doc.ID
			resp[i].Ok = false
			var forbiddenErr *model.ErrForbidden
			var unauthorizedErr *model.ErrUnauthorized
			if errors.As(validateErr, &forbiddenErr) {
				resp[i].Error, resp[i].Reason = "forbidden", forbiddenErr.Msg
			} else if errors.As(validateErr, &unauthorizedErr) {
				resp[i].Error, resp[i].Reason = "unauthorized", unauthorizedErr.Msg
			} else {
				resp[i].Error, resp[i].Reason = "internal_server_error", validateErr.Error()
			}
			vduSkip[i] = true
		}
	}

	putDoc := func(tx port.DatabaseTx, doc *model.Document) (string, error) {
		if !newEdits {
			err := tx.PutDocumentForReplication(r.Context(), doc)
			return doc.Rev, err
		}
		if doc.Deleted {
			tombstone, err := tx.DeleteDocument(r.Context(), doc.ID, doc.Rev)
			if err != nil {
				return "", err
			}
			return tombstone.Rev, nil
		}
		return tx.PutDocument(r.Context(), doc)
	}

	// All documents are written in one transaction, except when replicating
	// several leaves of the same document: a transaction can write a document
	// only once.
	batches := [][]int{make([]int, len(req.Docs))}
	for i := range req.Docs {
		batches[0][i] = i
	}
	if !newEdits {
		batches = model.UniqueIDBatches(req.Docs)
	}

	for _, batch := range batches {
		err = db.Transaction(r.Context(), func(tx port.DatabaseTx) error {
			for _, i := range batch {
				if vduSkip[i] {
					continue
				}
				doc := req.Docs[i]
				rev, err := putDoc(tx, doc)

				resp[i].ID = doc.ID
				if err != nil {
					resp[i].Ok = false
					switch {
					case errors.Is(err, port.ErrConflict):
						resp[i].Error, resp[i].Reason = "conflict", "Document update conflict."
					case errors.Is(err, storage.ErrNotFound), errors.Is(err, port.ErrNotFound):
						resp[i].Error, resp[i].Reason = "not_found", "missing"
					default:
						resp[i].Error, resp[i].Reason = "internal_server_error", err.Error()
					}
					s.Logger.Warnf(r.Context(), "failed to put document in bulk", "docID", doc.ID, "error", err)
				} else {
					resp[i].Ok = true
					resp[i].Rev = rev
				}
			}
			return nil
		})
		if err != nil {
			s.Logger.Errorf(r.Context(), "bulk docs transaction failed", "error", err)
			WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	// db.Transaction above already notifies change listeners for every
	// document written via tx.PutDocument/PutDocumentForReplication/
	// DeleteDocument once it commits, so no separate notify loop is needed
	// here.

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp) // nolint: errcheck
}

type BulkDocRequest struct {
	Docs     []*model.Document `json:"docs"`
	NewEdits *bool             `json:"new_edits,omitempty"`
}
