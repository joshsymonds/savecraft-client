//go:build !windows

package osfs

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
)

// ReadFileShared reads the file at path. On non-Windows platforms plain
// os.ReadFile already coexists with a game process renaming or deleting the
// file mid-read, so no special open mode is needed.
func ReadFileShared(path string) ([]byte, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("readfile %s: %w", path, err)
	}
	return data, nil
}

func openShared(path string) (*os.File, error) {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("open member: %w", err)
	}
	return file, nil
}

func readChunk(_ context.Context, f *os.File, data []byte) (int, error) {
	n, err := f.Read(data)
	if err != nil {
		return n, fmt.Errorf("read chunk: %w", err)
	}
	return n, nil
}

func openedPath(file *os.File) (string, error) {
	info, err := file.Stat()
	if err != nil {
		return "", fmt.Errorf("inspect handle: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fs.ErrPermission
	}
	if runtime.GOOS == "linux" {
		name, linkErr := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", file.Fd()))
		if linkErr != nil {
			return "", fmt.Errorf("read descriptor path: %w", linkErr)
		}
		return name, nil
	}
	resolved, err := filepath.EvalSymlinks(file.Name())
	if err != nil {
		return "", fmt.Errorf("inspect handle: %w", err)
	}
	current, err := os.Stat(resolved)
	if err != nil || !os.SameFile(current, info) {
		return "", fs.ErrPermission
	}
	return resolved, nil
}
