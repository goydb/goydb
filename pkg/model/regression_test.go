package model

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSortList_SecondFieldBreaksTies(t *testing.T) {
	docs := []*Document{
		{ID: "1", Data: map[string]interface{}{"a": 2, "b": 1}},
		{ID: "2", Data: map[string]interface{}{"a": 1, "b": 2}},
		{ID: "3", Data: map[string]interface{}{"a": 1, "b": 1}},
	}
	FindQuery{Sort: SortList{{Field: "a"}, {Field: "b"}}}.SortDocuments(docs)
	assert.Equal(t, []string{"3", "2", "1"}, []string{docs[0].ID, docs[1].ID, docs[2].ID})
}

// Documents that lack the field don't match, they must not fail the query.
func TestSelector_TypeMismatchDoesNotMatch(t *testing.T) {
	for _, selector := range []string{`{"f":{"$regex":"^a"}}`, `{"f":{"$all":["a"]}}`} {
		var q FindQuery
		require.NoError(t, json.Unmarshal([]byte(`{"selector":`+selector+`}`), &q))
		ok, err := q.Match(&Document{Data: map[string]interface{}{"other": 1}})
		assert.NoError(t, err)
		assert.False(t, ok)
	}
}

func TestUserSession_DropsSystemRoles(t *testing.T) {
	s := User{Name: "alice", Roles: []string{"_admin", "dev"}}.Session()
	assert.Equal(t, []string{"dev"}, s.Roles)
	assert.False(t, s.IsServerAdmin())
}

func TestReplicationConsecutiveFails_StorageTypes(t *testing.T) {
	for _, v := range []interface{}{float64(3), 3, int32(3), int64(3)} {
		assert.Equal(t, 3, ReplicationConsecutiveFails(&Document{Data: map[string]interface{}{"_replication_consecutive_fails": v}}))
	}
}
