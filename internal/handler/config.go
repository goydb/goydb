package handler

import (
	"encoding/json"
	"net/http"

	"github.com/goydb/goydb/pkg/model"
)

// ConfigAll handles GET /_config — returns all sections.
type ConfigAll struct {
	Base
}

func (s *ConfigAll) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close() //nolint:errcheck
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(s.Config.All()) // nolint: errcheck
}

// ConfigSection handles GET /_config/{section}.
type ConfigSection struct {
	Base
}

func (s *ConfigSection) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close() //nolint:errcheck
	section := pathVar(r, "section")
	kv, ok := s.Config.Section(section)
	if !ok {
		WriteError(w, http.StatusNotFound, "unknown_config_value")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(kv) // nolint: errcheck
}

// ConfigKey handles GET /_config/{section}/{key}.
type ConfigKey struct {
	Base
}

func (s *ConfigKey) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close() //nolint:errcheck
	val, ok := s.Config.Get(pathVar(r, "section"), pathVar(r, "key"))
	if !ok {
		WriteError(w, http.StatusNotFound, "unknown_config_value")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(val) // nolint: errcheck
}

// ConfigKeyPut handles PUT /_config/{section}/{key}.
// The request body must be a JSON-encoded string; the old value is returned.
type ConfigKeyPut struct {
	Base
}

func (s *ConfigKeyPut) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close() //nolint:errcheck
	var value string
	if err := json.NewDecoder(r.Body).Decode(&value); err != nil {
		WriteError(w, http.StatusBadRequest, "bad_request")
		return
	}

	section := pathVar(r, "section")
	if section == adminsSection && !model.IsHashedAdminPassword(value) {
		if value == "" {
			WriteError(w, http.StatusBadRequest, "admin password must not be empty")
			return
		}
		hash, err := model.HashAdminPassword(value)
		if err != nil {
			WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
		value = hash
	}

	old := s.Config.Set(section, pathVar(r, "key"), value)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(old) // nolint: errcheck
}

// ConfigReload handles POST /_node/{node}/_config/_reload.
// For an embedded server, config is always in-memory, so this is a no-op.
type ConfigReload struct {
	Base
}

func (s *ConfigReload) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close() //nolint:errcheck
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"ok": true}) // nolint: errcheck
}

// ConfigKeyDelete handles DELETE /_config/{section}/{key}.
type ConfigKeyDelete struct {
	Base
}

func (s *ConfigKeyDelete) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close() //nolint:errcheck
	old, ok := s.Config.Delete(pathVar(r, "section"), pathVar(r, "key"))
	if !ok {
		WriteError(w, http.StatusNotFound, "unknown_config_value")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(old) // nolint: errcheck
}
