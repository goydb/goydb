package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
)

// ValidateDocUpdate runs all validate_doc_update functions from all design
// documents in the database. If any validation throws, the error is returned
// immediately (first failure wins).
func ValidateDocUpdate(ctx context.Context, db port.Database, logger port.Logger,
	newDoc, oldDoc *model.Document,
	session *model.Session) error {

	return validateDocUpdate(ctx, db, logger, newDoc, oldDoc, session, nil, false)
}

// ValidateDocUpdateForReplication runs VDU functions for replication writes
// (new_edits=false). Whether each VDU function runs depends on:
//   - Global config [couchdb] validate_on_replication = true → all VDU functions run
//   - Per-design-doc "validate_on_replication": true → that VDU function runs
//   - Otherwise the VDU function is skipped (CouchDB default behaviour)
func ValidateDocUpdateForReplication(ctx context.Context, db port.Database, logger port.Logger,
	newDoc, oldDoc *model.Document,
	session *model.Session, config *ConfigStore) error {

	return validateDocUpdate(ctx, db, logger, newDoc, oldDoc, session, config, true)
}

// validateDocUpdate is the shared implementation for both normal and replication
// VDU execution.
func validateDocUpdate(ctx context.Context, db port.Database, logger port.Logger,
	newDoc, oldDoc *model.Document,
	session *model.Session, config *ConfigStore, isReplication bool) error {

	if err := checkDesignDocWrite(ctx, db, newDoc.ID, session); err != nil {
		return err
	}

	// When replicating, check the global config flag.
	globalEnabled := false
	if isReplication && config != nil {
		globalEnabled = configBool(config, "couchdb", "validate_on_replication", false)
	}
	// new_edits=false must not allow users to skip the checks that prevent
	// them from granting themselves roles.
	if isReplication && db.Name() == usersDBName && !session.IsServerAdmin() {
		globalEnabled = true
	}

	docs, _, err := db.AllDesignDocs(ctx)
	if err != nil {
		return err
	}

	for _, ddoc := range docs {
		fnStr, ok := ddoc.Data["validate_doc_update"].(string)
		if !ok || fnStr == "" {
			continue
		}

		// For replication writes, skip this VDU unless globally enabled or
		// the design document itself opts in.
		if isReplication && !globalEnabled && !ddocBool(ddoc, "validate_on_replication") {
			continue
		}

		lang := ddoc.Language()
		builder := db.ValidateEngine(lang)
		if builder == nil {
			// No engine for this language — skip.
			logger.Warnf(ctx, "no validate engine for language", "language", lang, "ddoc", ddoc.ID)
			continue
		}

		vs, err := builder(fnStr)
		if err != nil {
			// Compilation error — log and skip to avoid blocking all writes.
			logger.Warnf(ctx, "failed to compile validate_doc_update", "ddoc", ddoc.ID, "error", err)
			continue
		}

		jsNew := docToJSObj(newDoc)
		jsOld := docToJSObj(oldDoc)
		jsUserCtx := userCtxToJS(session, db.Name())
		jsSecObj := secObjToJS(ctx, db)

		if err := vs.ExecuteValidation(ctx, jsNew, jsOld, jsUserCtx, jsSecObj); err != nil {
			return err
		}
	}

	return nil
}

// liveDocument returns the current document, or nil if it doesn't exist or is
// deleted.
func liveDocument(ctx context.Context, db port.Database, docID string) (*model.Document, error) {
	doc, err := db.GetDocument(ctx, docID)
	if err != nil || doc == nil || doc.Deleted {
		return nil, err
	}
	return doc, nil
}

// validateAttachmentUpdate runs the validation functions for a change of the
// document's attachments, which creates a new revision with the same body.
func validateAttachmentUpdate(ctx context.Context, db port.Database, logger port.Logger,
	docID string, session *model.Session) error {
	if isLocalDoc(docID) {
		return nil
	}
	if err := checkDesignDocWrite(ctx, db, docID, session); err != nil {
		return err
	}
	doc, err := liveDocument(ctx, db, docID)
	if err != nil || doc == nil {
		return err // a missing document is reported by the update itself
	}
	return ValidateDocUpdate(ctx, db, logger, doc, doc, session)
}

// ddocBool reads a boolean field from a design document's Data map.
// Handles both JSON boolean true and the string "true".
func ddocBool(ddoc *model.Document, key string) bool {
	switch v := ddoc.Data[key].(type) {
	case bool:
		return v
	case string:
		return v == "true"
	}
	return false
}

// docToJSObj converts a model.Document to the flat map that CouchDB
// validate_doc_update functions expect.
func docToJSObj(doc *model.Document) map[string]interface{} {
	if doc == nil {
		return nil
	}
	m := make(map[string]interface{}, len(doc.Data)+3)
	for k, v := range doc.Data {
		m[k] = v
	}
	m["_id"] = doc.ID
	if doc.Rev != "" {
		m["_rev"] = doc.Rev
	}
	if doc.Deleted {
		m["_deleted"] = true
	}
	return m
}

// userCtxToJS builds the userCtx object for validate_doc_update.
func userCtxToJS(session *model.Session, dbName string) map[string]interface{} {
	roles := session.Roles
	if roles == nil {
		roles = []string{}
	}
	return map[string]interface{}{
		"name":  session.Name,
		"roles": roles,
		"db":    dbName,
	}
}

// secObjToJS builds the security object for validate_doc_update.
func secObjToJS(ctx context.Context, db port.Database) map[string]interface{} {
	sec, err := db.GetSecurity(ctx)
	if err != nil || sec == nil {
		return map[string]interface{}{
			"admins":  map[string]interface{}{"names": []string{}, "roles": []string{}},
			"members": map[string]interface{}{"names": []string{}, "roles": []string{}},
		}
	}

	toSlice := func(s []string) []string {
		if s == nil {
			return []string{}
		}
		return s
	}

	return map[string]interface{}{
		"admins": map[string]interface{}{
			"names": toSlice(sec.Admins.Names),
			"roles": toSlice(sec.Admins.Roles),
		},
		"members": map[string]interface{}{
			"names": toSlice(sec.Members.Names),
			"roles": toSlice(sec.Members.Roles),
		},
	}
}

// isLocalDoc returns true if the document ID starts with "_local/".
func isLocalDoc(docID string) bool {
	return strings.HasPrefix(docID, "_local/")
}

// writeValidationError writes the appropriate HTTP error for a VDU error.
// Returns true if an error was written (caller should return).
func writeValidationError(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	var forbiddenErr *model.ErrForbidden
	var unauthorizedErr *model.ErrUnauthorized
	if errors.As(err, &forbiddenErr) {
		WriteError(w, http.StatusForbidden, forbiddenErr.Msg)
		return true
	}
	if errors.As(err, &unauthorizedErr) {
		WriteError(w, http.StatusUnauthorized, unauthorizedErr.Msg)
		return true
	}
	WriteError(w, http.StatusInternalServerError, err.Error())
	return true
}
