package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/gorilla/sessions"
	"github.com/goydb/goydb/internal/adapter/logger"
	"github.com/goydb/goydb/internal/adapter/storage"
	"github.com/goydb/goydb/internal/adapter/view/gojaview"
	"github.com/goydb/goydb/internal/controller"
	"github.com/goydb/goydb/internal/service"
	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each of the 150 documents emits two rows: [n] and the shared key "all".
func setupViewLimitTest(t *testing.T) func(method, path, body string) (int, ViewResponse, string) {
	t.Helper()
	log := logger.NewNoLog()
	s, err := storage.Open(t.TempDir(), storage.WithLogger(log),
		storage.WithViewEngine("javascript", gojaview.NewViewServer),
		storage.WithReducerEngine("javascript", gojaview.NewReducerBuilder(log)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	// Deliberately not the default admin:secret
	r := mux.NewRouter()
	require.NoError(t, Router{
		Storage:      s,
		SessionStore: sessions.NewCookieStore([]byte("test-secret-32-bytes-long-enough")),
		Admins:       model.AdminUsers{{Username: "root", Password: "other"}},
		Replication:  &service.Replication{Storage: s, Logger: log},
		Logger:       log,
	}.Build(r))
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	db, err := s.CreateDatabase(t.Context(), "limit")
	require.NoError(t, err)

	const mapFn = "function(doc) { emit([doc.n], 1); emit('all', doc.n); }"
	_, err = db.PutDocument(t.Context(), &model.Document{ID: "_design/d", Data: map[string]interface{}{
		"_id": "_design/d", "language": "javascript",
		"views": map[string]interface{}{
			"map":   map[string]interface{}{"map": mapFn},
			"count": map[string]interface{}{"map": mapFn, "reduce": "_count"},
		},
	}})
	require.NoError(t, err)
	require.NoError(t, db.Transaction(t.Context(), func(tx port.DatabaseTx) error {
		// Descending, so that the insertion order differs from the order by ID.
		for n := 149; n >= 0; n-- {
			_, err := tx.PutDocument(t.Context(), &model.Document{
				ID: fmt.Sprintf("doc%03d", n), Data: map[string]interface{}{"n": n},
			})
			if err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, controller.Task{Storage: s, Logger: log}.ProcessAllTasks(t.Context()))

	return func(method, path, body string) (int, ViewResponse, string) {
		t.Helper()
		code, _, raw := rawAs(t, "root", "other", method, ts.URL+"/limit/_design/d/_view/"+path, body)
		var res ViewResponse
		_ = json.Unmarshal([]byte(raw), &res)
		return code, res, raw
	}
}

func TestView_ReturnsAllRowsWithoutLimit(t *testing.T) {
	query := setupViewLimitTest(t)
	for _, path := range []string{"map", "map?reduce=false", "count?reduce=false"} {
		code, res, raw := query("GET", path, "")
		require.Equal(t, http.StatusOK, code, raw)
		assert.Len(t, res.Rows, 300, path)
		assert.Equal(t, 300, *res.TotalRows, path)
	}
	_, res, _ := query("GET", "count?group=true", "")
	assert.Len(t, res.Rows, 151)
}

func TestView_LimitAndSkip(t *testing.T) {
	query := setupViewLimitTest(t)
	for _, path := range []string{"map?x=1", "map?reduce=false", "count?group=true"} {
		_, all, _ := query("GET", path, "")
		_, res, _ := query("GET", path+"&skip=2&limit=3", "")
		assert.Equal(t, all.Rows[2:5], res.Rows, path)
		_, res, _ = query("GET", path+"&limit=0", "")
		assert.Empty(t, res.Rows, path)
		_, res, _ = query("GET", path+"&skip=1000", "")
		assert.Empty(t, res.Rows, path)
	}
}

func TestView_EqualKeysAreOrderedByID(t *testing.T) {
	query := setupViewLimitTest(t)
	_, res, _ := query("GET", "map?key=%22all%22&limit=2", "")
	require.Len(t, res.Rows, 2)
	assert.Equal(t, "doc000", res.Rows[0].ID)
	assert.Equal(t, "doc001", res.Rows[1].ID)
	_, res, _ = query("GET", "map?key=%22all%22&limit=1&descending=true", "")
	require.Len(t, res.Rows, 1)
	assert.Equal(t, "doc149", res.Rows[0].ID)
}

// The queries have to run with the credentials of the request.
func TestViewQueries_UsesCredentialsOfRequest(t *testing.T) {
	query := setupViewLimitTest(t)
	code, _, raw := query("POST", "map/queries", `{"queries":[{"limit":1},{"limit":2}]}`)
	require.Equal(t, http.StatusOK, code, raw)
	var res struct {
		Results []ViewResponse `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &res), raw)
	require.Len(t, res.Results, 2)
	assert.Len(t, res.Results[0].Rows, 1)
	assert.Len(t, res.Results[1].Rows, 2)
}
