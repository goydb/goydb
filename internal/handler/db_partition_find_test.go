//go:build !nogoja

package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/goydb/goydb/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The limit applies to the documents of the partition, not to the whole
// database.
func TestPartitionFind_LimitAppliesToPartition(t *testing.T) {
	s, url, cleanup := setupMultiAuthTest(t)
	defer cleanup()
	db, err := s.CreateDatabase(t.Context(), "parts")
	require.NoError(t, err)
	for _, p := range []string{"a", "b", "c"} {
		for i := range 30 {
			_, err := db.PutDocument(t.Context(), &model.Document{
				ID:   fmt.Sprintf("%s:%02d", p, i),
				Data: map[string]interface{}{"type": "doc", "n": i, "other": true},
			})
			require.NoError(t, err)
		}
	}
	find := func(partition, query string) FindResponse {
		t.Helper()
		code, _, body := rawAs(t, "admin", "secret", "POST", url+"/parts/_partition/"+partition+"/_find", query)
		require.Equal(t, http.StatusOK, code, body)
		return decodeFind(t, body)
	}
	check := func(t *testing.T) {
		res := find("b", `{"selector":{"type":"doc"},"limit":10}`)
		require.Len(t, res.Docs, 10)
		assert.Equal(t, "b:00", res.Docs[0]["_id"])
		assert.Nil(t, res.ExecutionStats, "only returned on request")

		assert.Len(t, find("b", `{"selector":{"type":"doc"}}`).Docs, 25, "default limit")

		// page through the partition
		var ids []interface{}
		bookmark := ""
		for range 5 {
			res := find("b", `{"selector":{"type":"doc"},"limit":12,"bookmark":"`+bookmark+`"}`)
			for _, doc := range res.Docs {
				ids = append(ids, doc["_id"])
			}
			bookmark = res.Bookmark
		}
		require.Len(t, ids, 30)
		assert.Equal(t, "b:29", ids[29])

		res = find("b", `{"selector":{"type":"doc"},"skip":28,"fields":["n"],"execution_stats":true}`)
		require.Len(t, res.Docs, 2)
		assert.Contains(t, res.Docs[0], "n")
		assert.NotContains(t, res.Docs[0], "other")
		require.NotNil(t, res.ExecutionStats)
		assert.Equal(t, 2, res.ExecutionStats.ResultsReturned)

		assert.Empty(t, find("none", `{"selector":{"type":"doc"}}`).Docs)
	}
	t.Run("scan", check)
	t.Run("sorted", func(t *testing.T) {
		res := find("b", `{"selector":{"type":"doc"},"sort":[{"n":"desc"}],"limit":3}`)
		require.Len(t, res.Docs, 3)
		assert.Equal(t, "b:29", res.Docs[0]["_id"])
	})
	t.Run("index", func(t *testing.T) {
		code, _, body := rawAs(t, "admin", "secret", "POST", url+"/parts/_index", `{"index":{"fields":["type"]},"ddoc":"idx","name":"type"}`)
		require.Less(t, code, 300, body)
		require.Eventually(t, func() bool { // built in the background
			_, _, body := rawAs(t, "admin", "secret", "POST", url+"/parts/_find", `{"selector":{"type":"doc"},"limit":100}`)
			return len(decodeFind(t, body).Docs) == 90
		}, 30*time.Second, 20*time.Millisecond)
		check(t)
	})
}

func decodeFind(t *testing.T, body string) FindResponse {
	t.Helper()
	var res FindResponse
	require.NoError(t, json.Unmarshal([]byte(body), &res))
	return res
}
