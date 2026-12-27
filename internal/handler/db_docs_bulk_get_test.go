package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
	"github.com/goydb/goydb/pkg/replication"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBulkGet_Revisions(t *testing.T) {
	s, url, cleanup := setupMultiAuthTest(t)
	defer cleanup()
	ctx := t.Context()
	db, err := s.CreateDatabase(ctx, "bulkget")
	require.NoError(t, err)
	for _, hash := range []string{"bbb", "aaa"} {
		require.NoError(t, db.PutDocumentForReplication(ctx, &model.Document{
			ID: "d", Rev: "2-" + hash,
			Data: map[string]interface{}{
				"from":       hash,
				"_revisions": map[string]interface{}{"start": float64(2), "ids": []interface{}{hash, "x"}},
			},
		}))
	}

	type entry struct {
		OK    map[string]interface{} `json:"ok"`
		Error map[string]interface{} `json:"error"`
	}
	get := func(query, rev string) []entry {
		t.Helper()
		code, _, body := rawAs(t, "admin", "secret", "POST", url+"/bulkget/_bulk_get"+query,
			`{"docs":[{"id":"d","rev":"`+rev+`"}]}`)
		require.Equal(t, http.StatusOK, code)
		var res struct {
			Results []struct {
				Docs []entry `json:"docs"`
			} `json:"results"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &res))
		require.Len(t, res.Results, 1)
		return res.Results[0].Docs
	}

	for rev, from := range map[string]string{"": "bbb", "2-bbb": "bbb", "2-aaa": "aaa"} {
		docs := get("?revs=true", rev)
		require.Len(t, docs, 1, rev)
		assert.Equal(t, from, docs[0].OK["from"], rev)
		assert.Equal(t, "2-"+from, docs[0].OK["_rev"], rev)
		assert.NotContains(t, docs[0].OK, "_conflicts")
		assert.Equal(t, []interface{}{from, "x"}, docs[0].OK["_revisions"].(map[string]interface{})["ids"])
	}

	for _, rev := range []string{"1-x", "9-none"} {
		docs := get("", rev)
		require.Len(t, docs, 1)
		assert.Equal(t, "not_found", docs[0].Error["error"], rev)
		assert.Equal(t, rev, docs[0].Error["rev"])
	}

	assert.Len(t, get("?latest=true", "1-x"), 2, "both leaves descend from 1-x")
	assert.NotEmpty(t, get("?latest=true", "9-none")[0].Error)
}

// Pulling from a remote goydb has to transfer the content of attachments.
func TestBulkGet_AttachmentsAreReplicated(t *testing.T) {
	s, url, cleanup := setupMultiAuthTest(t)
	defer cleanup()
	ctx := t.Context()
	source, err := s.CreateDatabase(ctx, "source")
	require.NoError(t, err)
	_, err = source.PutDocument(ctx, &model.Document{ID: "d", Data: map[string]interface{}{}})
	require.NoError(t, err)
	_, err = source.PutAttachment(ctx, "d", &model.Attachment{
		Filename: "a.txt", ContentType: "text/plain", Reader: io.NopCloser(strings.NewReader("content")),
	})
	require.NoError(t, err)

	remote, err := replication.NewRemoteClient(strings.Replace(url, "http://", "http://admin:secret@", 1)+"/source", nil)
	require.NoError(t, err)
	docs, err := remote.BulkGet(ctx, []port.BulkGetRequest{{ID: "d"}})
	require.NoError(t, err)
	require.Len(t, docs, 1)

	_, err = s.CreateDatabase(ctx, "target")
	require.NoError(t, err)
	local := &replication.LocalDB{Storage: s, DBName: "target"}
	require.NoError(t, local.BulkDocs(ctx, docs, false))

	code, _, body := rawAs(t, "admin", "secret", "GET", url+"/target/d/a.txt", "")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "content", body)
}
