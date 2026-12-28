package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"

	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
)

type DBDocsBulkGet struct {
	Base
}

type bulkGetRequest struct {
	Docs []bulkGetDoc `json:"docs"`
}

type bulkGetDoc struct {
	ID  string `json:"id"`
	Rev string `json:"rev,omitempty"`
}

func (s *DBDocsBulkGet) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close() //nolint:errcheck

	db := Database{Base: s.Base}.Do(w, r)
	if db == nil {
		return
	}

	if _, ok := (Authenticator{Base: s.Base}.DB(w, r, db)); !ok {
		return
	}

	opts := r.URL.Query()
	revs := boolOption("revs", false, opts)
	latest := boolOption("latest", false, opts)
	attachments := boolOption("attachments", false, opts)

	var req bulkGetRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	type bulkGetResultEntry struct {
		ID   string                   `json:"id"`
		Docs []map[string]interface{} `json:"docs"`
	}

	results := make([]bulkGetResultEntry, len(req.Docs))
	for i, reqDoc := range req.Docs {
		entry := bulkGetResultEntry{ID: reqDoc.ID}
		docs, err := bulkGetRevision(r.Context(), db, reqDoc, latest)
		if err != nil {
			s.Logger.Warnf(r.Context(), "bulk get failed", "docID", reqDoc.ID, "error", err)
			entry.Docs = append(entry.Docs, bulkGetError(reqDoc, "internal_server_error", err.Error()))
		} else if len(docs) == 0 {
			entry.Docs = append(entry.Docs, bulkGetError(reqDoc, "not_found", "missing"))
		}
		for _, doc := range docs {
			entry.Docs = append(entry.Docs, map[string]interface{}{
				"ok": s.bulkGetDocData(r.Context(), db, doc, revs, attachments),
			})
		}
		results[i] = entry
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{ // nolint: errcheck
		"results": results,
	})
}

// bulkGetRevision returns the requested revision, which has to be a leaf, or the
// winning revision if none is given. With latest the leaves that descend from
// the revision are returned instead. The result is empty if there is none.
func bulkGetRevision(ctx context.Context, db port.Database, req bulkGetDoc, latest bool) ([]*model.Document, error) {
	winner, err := db.GetDocument(ctx, req.ID)
	if err != nil || winner == nil {
		return nil, err
	}
	if req.Rev == "" || winner.Rev == req.Rev {
		return []*model.Document{winner}, nil
	}

	leaf, err := db.GetLeaf(ctx, req.ID, req.Rev)
	if err != nil {
		return nil, err
	}
	if leaf != nil {
		return []*model.Document{leaf}, nil
	}
	if !latest {
		return nil, nil
	}

	leaves, err := db.GetLeaves(ctx, req.ID)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(leaves, func(leaf *model.Document) bool {
		return !slices.Contains(leaf.RevHistory, req.Rev)
	}), nil
}

func bulkGetError(req bulkGetDoc, code, reason string) map[string]interface{} {
	rev := req.Rev
	if rev == "" {
		rev = "undefined"
	}
	return map[string]interface{}{
		"error": map[string]interface{}{
			"id":     req.ID,
			"rev":    rev,
			"error":  code,
			"reason": reason,
		},
	}
}

// bulkGetDocData builds the JSON object of the document.
func (s *DBDocsBulkGet) bulkGetDocData(ctx context.Context, db port.Database, doc *model.Document, revs, attachments bool) map[string]interface{} {
	data := make(map[string]interface{}, len(doc.Data)+4)
	for k, v := range doc.Data {
		if k == "_conflicts" || k == "_revisions" {
			continue // only returned on request
		}
		data[k] = v
	}
	data["_id"] = doc.ID
	data["_rev"] = doc.Rev
	if doc.Deleted {
		data["_deleted"] = true
	}
	if revs {
		data["_revisions"] = doc.Revisions()
	}
	if len(doc.Attachments) == 0 {
		return data
	}

	atts := make(map[string]*model.Attachment, len(doc.Attachments))
	for name, att := range doc.Attachments {
		if att == nil {
			continue
		}
		a := *att
		if attachments {
			content, err := readAttachment(db, att.Digest)
			if err != nil {
				s.Logger.Warnf(ctx, "failed to read attachment", "docID", doc.ID, "attachment", name, "error", err)
			} else {
				a.Data = base64Encode(content)
				a.Stub = false
			}
		}
		atts[name] = &a
	}
	data["_attachments"] = atts
	return data
}

func readAttachment(db port.Database, digest string) ([]byte, error) {
	rd, err := db.AttachmentReader(digest)
	if err != nil {
		return nil, err
	}
	defer rd.Close() //nolint:errcheck
	return io.ReadAll(rd)
}
