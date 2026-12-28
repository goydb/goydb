// Package datadir confines file access to a directory.
//
// Names of databases, documents, attachments and indexes are chosen by clients.
// Whenever a file name is derived from such a name, it has to be resolved with
// this package instead of joining paths. The linter (see .golangci.yml) rejects
// direct file access elsewhere.
//
// Prefer Open and Create, which return an os.Root: the operating system then
// enforces that nothing outside of the directory is accessed, including through
// symbolic links. Path is for libraries that only accept a path.
package datadir

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrInvalidName is returned for names that don't refer to something within the
// directory.
var ErrInvalidName = errors.New("invalid file name")

// Dir is a directory. The directory itself is trusted, names within are not.
type Dir string

// Path returns the path of name, which must be located within the directory.
// Symbolic links are not resolved.
func (d Dir) Path(name string) (string, error) {
	if !filepath.IsLocal(name) || filepath.Clean(name) == "." || strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("%w: %q", ErrInvalidName, name)
	}
	return filepath.Join(string(d), name), nil
}

// Sub returns the directory called name.
func (d Dir) Sub(name string) (Dir, error) {
	p, err := d.Path(name)
	return Dir(p), err
}

// Open opens the directory, which has to exist. The caller has to close it.
func (d Dir) Open() (*os.Root, error) {
	return os.OpenRoot(string(d))
}

// Create is like Open but creates the directory if necessary.
func (d Dir) Create() (*os.Root, error) {
	if err := os.MkdirAll(string(d), 0755); err != nil {
		return nil, err
	}
	return d.Open()
}

// ReadDir returns the entries of the directory.
func (d Dir) ReadDir() ([]os.DirEntry, error) {
	return os.ReadDir(string(d))
}

// RemoveAll removes name and everything below it. It's not an error if it
// doesn't exist.
func (d Dir) RemoveAll(name string) error {
	if _, err := d.Path(name); err != nil {
		return err
	}
	root, err := d.Open()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck
	return root.RemoveAll(name)
}
