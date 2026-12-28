package datadir

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPath(t *testing.T) {
	d := Dir("/data")
	for _, name := range []string{"a", "a.b", "..a", "a/b", "a/../b", "indexes:_design/d:name.bleve"} {
		p, err := d.Path(name)
		assert.NoError(t, err, name)
		assert.Equal(t, filepath.Join("/data", name), p)
	}
	for _, name := range []string{"", ".", "a/..", "..", "../a", "a/../../b", "/a", "a\x00b"} {
		_, err := d.Path(name)
		assert.ErrorIs(t, err, ErrInvalidName, "%q", name)
		assert.ErrorIs(t, d.RemoveAll(name), ErrInvalidName, "%q", name)
	}
}

func TestRemoveAll(t *testing.T) {
	parent := t.TempDir()
	outside := filepath.Join(parent, "outside")
	require.NoError(t, os.WriteFile(outside, nil, 0600))
	d := Dir(filepath.Join(parent, "data"))
	require.NoError(t, d.RemoveAll("missing"), "the directory doesn't exist")

	root, err := d.Create()
	require.NoError(t, err)
	defer root.Close() //nolint:errcheck
	require.NoError(t, root.MkdirAll("a/b", 0755))
	require.NoError(t, os.Symlink(parent, filepath.Join(string(d), "a", "link")))
	require.NoError(t, d.RemoveAll("a"))
	assert.NoDirExists(t, filepath.Join(string(d), "a"))
	assert.FileExists(t, outside, "links are not followed")
	require.NoError(t, d.RemoveAll("missing"))
}

func TestOpen_RefusesLinksToTheOutside(t *testing.T) {
	parent := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(parent, "outside"), nil, 0600))
	d := Dir(filepath.Join(parent, "data"))
	root, err := d.Create()
	require.NoError(t, err)
	defer root.Close() //nolint:errcheck
	require.NoError(t, os.Symlink("../outside", filepath.Join(string(d), "link")))
	_, err = root.Open("link")
	assert.Error(t, err)
	_, err = root.Open("../outside")
	assert.Error(t, err)
}
