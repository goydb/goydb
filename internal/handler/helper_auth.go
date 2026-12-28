package handler

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/gorilla/mux"
	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
)

const (
	usersDBName   = "_users"
	userDocPrefix = "org.couchdb.user:"
)

type Authenticator struct {
	Base
	RequiresAdmin bool
}

func (a Authenticator) Authenticate(ctx context.Context, username, password string) port.SessionBuilder {
	sb, _ := a.AuthenticateWithUser(ctx, username, password)
	return sb
}

// isServerAdminName reports whether a server admin with the name exists, either
// configured on startup or in the admins config section.
func (b Base) isServerAdminName(name string) bool {
	if b.Admins.Has(name) {
		return true
	}
	if b.Config == nil {
		return false
	}
	_, ok := b.Config.Get(adminsSection, name)
	return ok
}

// AuthenticateWithUser is like Authenticate but also returns the *model.User
// when authenticated via the _users database. Returns nil user for server
// admins (they have no user document).
func (a Authenticator) AuthenticateWithUser(ctx context.Context, username, password string) (port.SessionBuilder, *model.User) {
	admin := a.Admins.Authenticate(username, password)
	if admin != nil {
		return admin, nil
	}
	if a.Config != nil {
		if hash, ok := a.Config.Get(adminsSection, username); ok && model.VerifyAdminPassword(hash, password) {
			return &model.AdminUser{Username: username}, nil
		}
	}

	db, err := a.Storage.Database(ctx, usersDBName)
	if err != nil {
		a.Logger.Warnf(ctx, "failed to load users database", "error", err)
		return nil, nil
	}
	doc, err := db.GetDocument(ctx, userDocPrefix+username)
	if err != nil {
		a.Logger.Warnf(ctx, "failed to load user document", "username", username, "error", err)
		return nil, nil
	}
	if doc != nil {
		var u model.User
		err = u.FromDocument(doc)
		if err != nil {
			a.Logger.Warnf(ctx, "failed to parse user document", "error", err)
			return nil, nil
		}
		ok, err := u.VerifyPassword(password)
		if err != nil {
			a.Logger.Warnf(ctx, "failed to verify password", "error", err)
			return nil, nil
		}
		if ok {
			return &u, &u
		}
	}

	return nil, nil
}

func (a Authenticator) Auth(r *http.Request) (*model.Session, string) {
	for _, h := range buildAuthChain(a.Base) {
		if s, ok := h.Authenticate(r); ok {
			return s, h.Name()
		}
	}
	return &model.Session{}, ""
}

func (a Authenticator) Do(w http.ResponseWriter, r *http.Request) (*model.Session, bool) {
	s, _ := a.Auth(r)
	if s == nil {
		WriteError(w, http.StatusBadRequest, "session is invalid")
		return nil, false
	}

	if !s.Authenticated() {
		if a.RequiresAdmin {
			WriteError(w, http.StatusUnauthorized, "You are not authorized as a server admin.")
			return nil, false
		} else {
			WriteError(w, http.StatusUnauthorized, "You are not authorized to access this db.")
			return nil, false
		}
	}

	if a.RequiresAdmin && !s.IsServerAdmin() {
		WriteError(w, http.StatusUnauthorized, "You are not a server admin.")
		return nil, false
	}

	return s, true
}

// DB authorizes the request against the security object of db. Server admins
// always have access; database admins are implicitly members.
func (a Authenticator) DB(w http.ResponseWriter, r *http.Request, db port.Database) (*model.Session, bool) {
	// Only authenticate here: RequiresAdmin refers to admins of the database,
	// which do not have to be server admins.
	s, ok := Authenticator{Base: a.Base}.Do(w, r)
	if !ok {
		return nil, false
	}
	if s.IsServerAdmin() {
		return s, true
	}

	sec, err := db.GetSecurity(r.Context())
	if err != nil {
		a.Logger.Errorf(r.Context(), "failed to get security", "error", err)
		WriteError(w, http.StatusInternalServerError, "failed to load the security object")
		return nil, false
	}

	if sessionListed(s, sec.Admins.Names, sec.Admins.Roles) {
		return s, true
	}

	if !a.RequiresAdmin {
		// CouchDB semantics: empty Members = any authenticated user may access.
		member := (len(sec.Members.Names) == 0 && len(sec.Members.Roles) == 0) ||
			sessionListed(s, sec.Members.Names, sec.Members.Roles)
		// User documents contain credentials, so like CouchDB only let
		// regular users see their own.
		if member && (db.Name() != usersDBName || isOwnUserDocRequest(r, s)) {
			return s, true
		}
	}

	WriteError(w, http.StatusUnauthorized, "You are not authorized to access this db.")
	return nil, false
}

func sessionListed(s *model.Session, names, roles []string) bool {
	if slices.Contains(names, s.Name) {
		return true
	}
	return slices.ContainsFunc(roles, func(role string) bool {
		return slices.Contains(s.Roles, role)
	})
}

// isDatabaseAdmin reports whether the session has admin access to db, either as
// server admin or by the security object.
func isDatabaseAdmin(ctx context.Context, db port.Database, s *model.Session) (bool, error) {
	if s == nil {
		return false, nil
	}
	if s.IsServerAdmin() {
		return true, nil
	}
	sec, err := db.GetSecurity(ctx)
	if err != nil {
		return false, err
	}
	return sessionListed(s, sec.Admins.Names, sec.Admins.Roles), nil
}

// checkDesignDocWrite returns an ErrUnauthorized if docID is a design document
// and the session isn't an admin of the database. Design documents contain code
// that runs on the server and rules that apply to all users.
func checkDesignDocWrite(ctx context.Context, db port.Database, docID string, s *model.Session) error {
	if !strings.HasPrefix(docID, string(model.DesignDocPrefix)) {
		return nil
	}
	admin, err := isDatabaseAdmin(ctx, db, s)
	if err != nil {
		return err
	}
	if !admin {
		return &model.ErrUnauthorized{Msg: "You are not a db or server admin."}
	}
	return nil
}

// isOwnUserDocRequest reports whether the request addresses exactly the
// session user's document in the _users database (or one of its attachments).
func isOwnUserDocRequest(r *http.Request, s *model.Session) bool {
	if r.Method == "COPY" { // the destination is a different document
		return false
	}
	route := mux.CurrentRoute(r)
	if route == nil {
		return false
	}
	tpl, err := route.GetPathTemplate()
	if err != nil || (tpl != "/{db}/{docid}" && tpl != "/{db}/{docid}/{attachment}") {
		return false
	}
	return pathVar(r, "docid") == userDocPrefix+s.Name
}
