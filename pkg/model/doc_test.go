package model

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHasRevision_CurrentRev(t *testing.T) {
	doc := Document{Rev: "2-abc"}
	assert.True(t, doc.HasRevision("2-abc"))
}

func TestHasRevision_AncestorRev(t *testing.T) {
	doc := Document{Rev: "3-abc", RevHistory: []string{"3-abc", "2-def", "1-ghi"}}
	assert.True(t, doc.HasRevision("2-def"))
	assert.True(t, doc.HasRevision("1-ghi"))
}

func TestHasRevision_Missing(t *testing.T) {
	doc := Document{Rev: "2-abc", RevHistory: []string{"2-abc", "1-xyz"}}
	assert.False(t, doc.HasRevision("1-unknown"))
}

func TestHasRevision_EmptyHistory(t *testing.T) {
	doc := Document{Rev: "2-abc"}
	assert.True(t, doc.HasRevision("2-abc"))
	assert.False(t, doc.HasRevision("1-old"))
}

func TestRevisions_WithHistory(t *testing.T) {
	doc := Document{
		Rev:        "3-abc",
		RevHistory: []string{"3-abc", "2-def", "1-ghi"},
	}
	revs := doc.Revisions()
	assert.Equal(t, int64(3), revs.Start)
	assert.Equal(t, []string{"abc", "def", "ghi"}, revs.IDs)
}

func TestRevisions_FallbackNoHistory(t *testing.T) {
	doc := Document{Rev: "2-xyz"}
	revs := doc.Revisions()
	assert.Equal(t, int64(2), revs.Start)
	assert.Equal(t, []string{"xyz"}, revs.IDs)
}

func TestWinnerRev_HigherGenWins(t *testing.T) {
	assert.Equal(t, "2-a", WinnerRev([]string{"1-z", "2-a"}))
}

func TestWinnerRev_TieBreakerHash(t *testing.T) {
	assert.Equal(t, "1-abc", WinnerRev([]string{"1-aab", "1-abc"}))
}

func TestWinnerRev_Single(t *testing.T) {
	assert.Equal(t, "3-xyz", WinnerRev([]string{"3-xyz"}))
}

func TestNextLocalRevision_EmptyRev(t *testing.T) {
	doc := Document{}
	assert.Equal(t, "0-1", doc.NextLocalRevision())
}

func TestNextLocalRevision_Increment(t *testing.T) {
	doc := Document{Rev: "0-1"}
	assert.Equal(t, "0-2", doc.NextLocalRevision())

	doc.Rev = "0-5"
	assert.Equal(t, "0-6", doc.NextLocalRevision())

	doc.Rev = "0-99"
	assert.Equal(t, "0-100", doc.NextLocalRevision())
}

func TestNextLocalRevision_MigrationFromContentHash(t *testing.T) {
	// A _local doc that was stored with the old content-hash scheme
	// should migrate to "0-1" on next write.
	doc := Document{Rev: "1-abc123"}
	assert.Equal(t, "0-1", doc.NextLocalRevision())
}

func TestMarshalJSON_FlattensDataAndMetaFields(t *testing.T) {
	doc := Document{
		ID:   "doc1",
		Rev:  "2-abc",
		Data: map[string]interface{}{"foo": "bar"},
		Attachments: map[string]*Attachment{
			"file.txt": {ContentType: "text/plain", Digest: "sha1-xyz", Stub: true},
		},
	}

	b, err := json.Marshal(doc)
	require.NoError(t, err)

	var out map[string]interface{}
	require.NoError(t, json.Unmarshal(b, &out))

	assert.Equal(t, "doc1", out["_id"])
	assert.Equal(t, "2-abc", out["_rev"])
	assert.Equal(t, "bar", out["foo"])
	assert.NotContains(t, out, "data")
	assert.Contains(t, out, "_attachments")
}

func TestMarshalJSON_UnmarshalJSON_RoundTrip(t *testing.T) {
	doc := Document{
		ID:   "doc1",
		Rev:  "3-def",
		Data: map[string]interface{}{"value": float64(42)},
		Attachments: map[string]*Attachment{
			"file.txt": {ContentType: "text/plain", Digest: "sha1-xyz", Length: 10, Stub: true, Revpos: 1},
		},
	}

	b, err := json.Marshal(doc)
	require.NoError(t, err)

	var roundTripped Document
	require.NoError(t, json.Unmarshal(b, &roundTripped))

	assert.Equal(t, doc.ID, roundTripped.ID)
	assert.Equal(t, doc.Rev, roundTripped.Rev)
	assert.Equal(t, doc.Data["value"], roundTripped.Data["value"])
	assert.Equal(t, doc.Attachments["file.txt"].Digest, roundTripped.Attachments["file.txt"].Digest)
}

func TestWinningLeaf_LiveBeatsDeleted(t *testing.T) {
	assert.Equal(t, "1-a", WinningLeaf(map[string]bool{"1-a": false, "5-z": true}))
	assert.Equal(t, "5-z", WinningLeaf(map[string]bool{"1-a": true, "5-z": true}))
}

// Histories stored by earlier versions may contain conflicting revisions.
func TestRevisions_StopsAtForeignRevision(t *testing.T) {
	doc := Document{Rev: "3-c", RevHistory: []string{"3-c", "2-b", "1-a", "2-x"}}
	assert.Equal(t, Revisions{Start: 3, IDs: []string{"c", "b", "a"}}, doc.Revisions())
}
