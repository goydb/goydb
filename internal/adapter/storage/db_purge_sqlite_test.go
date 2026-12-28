//go:build sqlite

package storage

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Documents are referenced by foreign keys, so purging has to remove all of
// their records.
func TestPurge_SQLite(t *testing.T) {
	s, cleanup := openStorage(t)
	defer cleanup()
	db, err := s.CreateDatabase(t.Context(), "litedb", map[string]string{"engine": "sqlite"})
	require.NoError(t, err)
	testPurge(t, db)
}
