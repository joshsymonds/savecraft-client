package osfs

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadDirDoesNotFormatPrivatePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CANARY-missing")
	entries, err := New().ReadDir(path)
	if entries != nil || !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("expected no entries and a missing directory error")
	}
	pathErr, ok := errors.AsType[*fs.PathError](err)
	if !ok || pathErr.Path != path {
		t.Fatal("lost original directory path error")
	}
	if strings.Contains(err.Error(), "CANARY") {
		t.Error("directory inventory formatted the missing path")
	}
}
