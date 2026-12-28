package handler

import "net/http"

// requireAdmin wraps a server-level handler so that only server admins reach
// it. Use it for handlers that don't authenticate the request themselves.
func (b Base) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := (Authenticator{Base: b, RequiresAdmin: true}.Do(w, r)); !ok {
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireMember wraps a database-level handler so that only members (and
// admins) of the database reach it.
func (b Base) requireMember(next http.Handler) http.Handler {
	return b.requireDB(next, false)
}

// requireDBAdmin wraps a database-level handler so that only admins of the
// database and server admins reach it.
func (b Base) requireDBAdmin(next http.Handler) http.Handler {
	return b.requireDB(next, true)
}

func (b Base) requireDB(next http.Handler, admin bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		db := Database{Base: b}.Do(w, r)
		if db == nil {
			return
		}
		if _, ok := (Authenticator{Base: b, RequiresAdmin: admin}.DB(w, r, db)); !ok {
			return
		}
		next.ServeHTTP(w, r)
	})
}
