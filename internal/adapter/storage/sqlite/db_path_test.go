//go:build sqlite

package sqlite

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The file has to be the one that belongs to the path, whatever it contains.
func TestOpen_SpecialCharactersInPath(t *testing.T) {
	for _, name := range []string{"plain", "a%41", "a?mode=memory", "a#b", "100%", "a b+c"} {
		dir := filepath.Join(t.TempDir(), "data")
		require.NoError(t, os.Mkdir(dir, 0755))
		db, err := Open(filepath.Join(dir, name))
		require.NoError(t, err, name)
		assert.FileExists(t, filepath.Join(dir, name+".sqlite3"))
		require.NoError(t, db.Delete())
		files, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, files)
	}
}
