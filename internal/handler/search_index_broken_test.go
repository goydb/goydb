//go:build !nosearch && !nogoja

package handler

import (
	"net/http"
	"testing"
	"time"

	"github.com/goydb/goydb/internal/adapter/storage"
	"github.com/goydb/goydb/internal/adapter/view/gojaview"
	"github.com/goydb/goydb/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A search index whose function can't be used must not lock its files,
// otherwise saving the design document again blocks all writes.
func TestSearchIndex_InvalidFunctionCanBeCorrected(t *testing.T) {
	s, url, cleanup := setupMultiAuthTest(t, storage.WithViewEngine("javascript", gojaview.NewViewServer))
	defer cleanup()
	db, err := s.CreateDatabase(t.Context(), "db")
	require.NoError(t, err)

	put := func(lang, fn string) int {
		code, _, _ := rawAs(t, "admin", "secret", "PUT", url+"/db/_design/d", `{"language":"`+lang+`","indexes":{"i":{"index":"`+fn+`"}}}`)
		return code
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 2 {
			assert.GreaterOrEqual(t, put("javascript", "function(doc) {"), 400)
			assert.GreaterOrEqual(t, put("unknown", "function(doc) {}"), 400)
		}
		assert.Equal(t, http.StatusCreated, put("javascript", "function(doc) { index('a', doc.a) }"))
		_, err := db.PutDocument(t.Context(), &model.Document{ID: "x"})
		assert.NoError(t, err)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("writes are blocked")
	}
}
