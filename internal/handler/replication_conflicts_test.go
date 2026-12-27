package handler

import (
	"io"
	"strings"
	"testing"

	"github.com/goydb/goydb/internal/adapter/logger"
	"github.com/goydb/goydb/pkg/model"
	"github.com/goydb/goydb/pkg/port"
	"github.com/goydb/goydb/pkg/replication"
	"github.com/goydb/goydb/pkg/replicator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// All conflicting revisions have to arrive at the target, also the ones that
// are added later and don't change the winner.
func TestReplication_FromLocalIncludesConflicts(t *testing.T) {
	s, url, cleanup := setupMultiAuthTest(t)
	defer cleanup()
	ctx := t.Context()
	source, err := s.CreateDatabase(ctx, "source")
	require.NoError(t, err)

	put := func(hash string) {
		t.Helper()
		require.NoError(t, source.PutDocumentForReplication(ctx, &model.Document{
			ID: "d", Rev: "2-" + hash,
			Data: map[string]interface{}{
				"from":       hash,
				"_revisions": map[string]interface{}{"start": float64(2), "ids": []interface{}{hash, "x"}},
			},
		}))
	}
	put("ccc")
	put("bbb")
	_, err = source.PutAttachment(ctx, "d", &model.Attachment{
		Filename: "a.txt", ContentType: "text/plain", Reader: io.NopCloser(strings.NewReader("content")),
	})
	require.NoError(t, err)
	winner, err := source.GetDocument(ctx, "d")
	require.NoError(t, err)

	remote, err := replication.NewRemoteClient(strings.Replace(url, "http://", "http://admin:secret@", 1)+"/remote", nil)
	require.NoError(t, err)
	targets := map[string]port.ReplicationPeer{
		"local":  &replication.LocalDB{Storage: s, DBName: "local"},
		"remote": remote,
	}
	for name := range targets {
		_, err := s.CreateDatabase(ctx, name)
		require.NoError(t, err)
	}
	replicate := func() {
		t.Helper()
		for name, target := range targets {
			_, err := replicator.NewReplicator(
				&replication.LocalDB{Storage: s, DBName: "source"}, target,
				&model.ReplicationDoc{Source: "source", Target: name}, logger.NewNoLog(),
			).Run(ctx)
			require.NoError(t, err)
		}
	}
	check := func(want ...string) {
		t.Helper()
		for name := range targets {
			db, err := s.Database(ctx, name)
			require.NoError(t, err)
			leaves, err := db.GetLeaves(ctx, "d")
			require.NoError(t, err)
			var got []string
			for _, leaf := range leaves {
				got = append(got, leaf.Rev)
				if leaf.Rev != winner.Rev {
					assert.Equal(t, leaf.Rev, "2-"+leaf.Data["from"].(string), "body belongs to the revision")
				}
			}
			assert.ElementsMatch(t, want, got, name)

			doc, err := db.GetDocument(ctx, "d")
			require.NoError(t, err)
			assert.Equal(t, winner.Rev, doc.Rev, name)
			assert.Contains(t, doc.Attachments, "a.txt")
			_, _, body := rawAs(t, "admin", "secret", "GET", url+"/"+name+"/d/a.txt", "")
			assert.Equal(t, "content", body, name)
		}
	}

	replicate()
	check(winner.Rev, "2-bbb")
	put("aaa")
	replicate()
	check(winner.Rev, "2-bbb", "2-aaa")
}
