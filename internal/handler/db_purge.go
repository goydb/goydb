package handler

import (
	"encoding/json"
	"net/http"
	"regexp"
)

var revRegexp = regexp.MustCompile(`^[0-9]+-.+$`)

// DBPurge handles POST /{db}/_purge.
// Accepts a JSON object mapping document IDs to arrays of revision IDs, removes
// these revisions permanently and returns the ones that were removed. Only leaf
// revisions can be purged.
type DBPurge struct {
	Base
}

func (s *DBPurge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close() //nolint:errcheck

	db := Database{Base: s.Base}.Do(w, r)
	if db == nil {
		return
	}

	// Purging can't be undone, so as in CouchDB it's reserved to server admins.
	if _, ok := (Authenticator{Base: s.Base, RequiresAdmin: true}.Do(w, r)); !ok {
		return
	}

	var body map[string][]string
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	for _, revs := range body {
		for _, rev := range revs {
			if !revRegexp.MatchString(rev) {
				WriteError(w, http.StatusBadRequest, "invalid rev format: "+rev)
				return
			}
		}
	}

	purged, err := db.Purge(r.Context(), body)
	if err != nil {
		WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{ // nolint: errcheck
		"purge_seq": nil,
		"purged":    purged,
	})
}

// DBPurgedInfosLimitGet handles GET /{db}/_purged_infos_limit.
type DBPurgedInfosLimitGet struct {
	Base
}

func (s *DBPurgedInfosLimitGet) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close() //nolint:errcheck

	db := Database{Base: s.Base}.Do(w, r)
	if db == nil {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(1000) // nolint: errcheck
}

// DBPurgedInfosLimitPut handles PUT /{db}/_purged_infos_limit.
type DBPurgedInfosLimitPut struct {
	Base
}

func (s *DBPurgedInfosLimitPut) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close() //nolint:errcheck

	db := Database{Base: s.Base}.Do(w, r)
	if db == nil {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"ok": true}) // nolint: errcheck
}
