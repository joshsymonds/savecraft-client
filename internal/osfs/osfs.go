// Package osfs provides a real filesystem implementation of daemon.FS.
package osfs

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// OSFS delegates to the os package. Zero-value is ready to use.
type OSFS struct{}

// New returns an OSFS instance.
func New() *OSFS { return &OSFS{} }

// Stat returns file info for the given path.
func (*OSFS) Stat(path string) (fs.FileInfo, error) {
	info, err := os.Stat(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	return info, nil
}

// Preserve the filesystem cause without formatting a private save path.
type readDirError struct{ cause error }

func (e *readDirError) Error() string { return "read directory" }
func (e *readDirError) Unwrap() error { return e.cause }

// ReadDir returns directory entries for the given path.
func (*OSFS) ReadDir(path string) ([]fs.DirEntry, error) {
	entries, err := os.ReadDir(filepath.Clean(path))
	if err != nil {
		return nil, &readDirError{err}
	}
	return entries, nil
}

// ReadFile returns the contents of the file at the given path.
func (*OSFS) ReadFile(path string) ([]byte, error) {
	if err := saveFile(path); err != nil {
		return nil, err
	}
	return ReadFileShared(path)
}

// EvalSymlinks resolves any symbolic links in path. It errors if the path
// does not exist (callers handle not-yet-existing save dirs by resolving the
// deepest existing ancestor).
func (*OSFS) EvalSymlinks(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("eval symlinks %s: %w", path, err)
	}
	return resolved, nil
}

// saveFile rejects directory, pipe and symlink notifications, including
// replacements that occurred after a scan enumerated the directory.
func saveFile(path string) error {
	info, err := os.Lstat(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("inspect save: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fs.ErrNotExist
	}
	return nil
}
