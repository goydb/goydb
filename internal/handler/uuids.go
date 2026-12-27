package handler

import (
	"encoding/json"
	"net/http"
	"strconv"

	uuid "github.com/satori/go.uuid"
)

// maxUUIDCount matches the default of CouchDB's uuids/max_count.
const maxUUIDCount = 1000

type UUIDs struct{}

func (s *UUIDs) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close() //nolint:errcheck

	count, err := strconv.ParseInt(r.URL.Query().Get("count"), 10, 64)
	if err != nil {
		count = 1
	}
	if count < 0 || count > maxUUIDCount {
		WriteError(w, http.StatusBadRequest, "count parameter must be between 0 and "+strconv.Itoa(maxUUIDCount))
		return
	}

	response := &UUIDsResponse{
		Uuids: make([]string, count),
	}

	for i := int64(0); i < count; i++ {
		u2 := uuid.NewV4()
		response.Uuids[i] = u2.String()
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response) // nolint: errcheck
}

type UUIDsResponse struct {
	Uuids []string `json:"uuids"`
}
