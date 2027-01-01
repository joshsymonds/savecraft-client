package osfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestReadDirDoesNotFormatPrivatePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CANARY-missing")
	entries, err := New().ReadDir(path)
	if entries != nil || !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("expected no entries and a missing directory error")
	}
	checkPrivatePathError(t, err, path, fs.ErrNotExist)
}

func checkPrivatePathError(t *testing.T, err error, path string, cause error) {
	t.Helper()
	pathErr, ok := errors.AsType[*fs.PathError](errors.Unwrap(err))
	if !ok || pathErr.Path != path || !errors.Is(err, cause) {
		t.Fatal("lost original filesystem error")
	}
	// Check every wrapper up to the original native error.
	for errors.Is(errors.Unwrap(err), pathErr) {
		if strings.Contains(err.Error(), "CANARY") {
			t.Errorf("%s formatted a private path", pathErr.Op)
		}
		err = errors.Unwrap(err)
	}
}

func TestDeniedSaveDoesNotFormatPrivatePath(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("requires unprivileged Linux file permissions")
	}
	dir := t.TempDir()
	member := filepath.Join(dir, "CANARY-member.sav")
	if err := os.WriteFile(member, []byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	files := New()
	if _, err := files.Stat(member); err != nil {
		t.Fatal("member must be visible to inventory")
	}
	err := files.ReadSave(t.Context(), member, make([]byte, 1), func(string) bool { return true })
	checkPrivatePathError(t, err, member, fs.ErrPermission)
	_, err = files.ReadFile(member)
	checkPrivatePathError(t, err, member, fs.ErrPermission)
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	_, err = files.Stat(member)
	checkPrivatePathError(t, err, member, fs.ErrPermission)
}

func TestMissingSaveDoesNotFormatPrivatePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CANARY-missing")
	files := New()
	_, err := files.Stat(path)
	checkPrivatePathError(t, err, path, fs.ErrNotExist)
	_, err = files.EvalSymlinks(path)
	checkPrivatePathError(t, err, path, fs.ErrNotExist)
	_, err = files.ReadFile(path)
	checkPrivatePathError(t, err, path, fs.ErrNotExist)
	_, err = ReadFileShared(path)
	checkPrivatePathError(t, err, path, fs.ErrNotExist)
}

type readProbeError struct{ calls int }

func (e *readProbeError) Error() string {
	e.calls++
	return "CANARY-read"
}

func TestReadExactDoesNotFormatCause(t *testing.T) {
	for _, dst := range [][]byte{nil, {0}} {
		probe := &readProbeError{}
		err := readExact(t.Context(), func([]byte) (int, error) { return 0, probe }, dst)
		if !errors.Is(err, probe) || strings.Contains(err.Error(), "CANARY") || probe.calls != 0 {
			t.Errorf("read size %d lost or formatted the cause", len(dst))
		}
	}
}
