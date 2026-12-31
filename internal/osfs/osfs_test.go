package osfs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
)

// Verify OSFS implements daemon.FS at compile time.
var _ daemon.FS = (*OSFS)(nil)

func TestStat_ExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.txt")
	os.WriteFile(path, []byte("hello"), 0o644)

	osfs := New()
	info, err := osfs.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Name() != "test.txt" {
		t.Errorf("Name = %q, want test.txt", info.Name())
	}
	if info.Size() != 5 {
		t.Errorf("Size = %d, want 5", info.Size())
	}
}

func TestStat_NotFound(t *testing.T) {
	osfs := New()
	_, err := osfs.Stat("/nonexistent/path")
	if err == nil {
		t.Fatal("expected error for nonexistent path")
	}
}

func TestReadFile_Success(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "data.bin")
	os.WriteFile(path, []byte("content"), 0o644)

	osfs := New()
	data, err := osfs.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != "content" {
		t.Errorf("data = %q, want content", string(data))
	}
}

func TestReadFile_NotFound(t *testing.T) {
	osfs := New()
	_, err := osfs.ReadFile("/nonexistent/file")
	if err == nil {
		t.Fatal("expected error for nonexistent file")
	}
}

func TestReadDir_Success(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644)
	os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b"), 0o644)
	os.Mkdir(filepath.Join(dir, "subdir"), 0o755)

	osfs := New()
	entries, err := osfs.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}

	names := make(map[string]bool)
	for _, entry := range entries {
		names[entry.Name()] = true
	}

	for _, want := range []string{"a.txt", "b.txt", "subdir"} {
		if !names[want] {
			t.Errorf("missing entry %q", want)
		}
	}
}

func TestReadDir_IncludesTypes(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "file.txt"), []byte("x"), 0o644)
	os.Mkdir(filepath.Join(dir, "subdir"), 0o755)

	osfs := New()
	entries, err := osfs.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}

	for _, entry := range entries {
		switch entry.Name() {
		case "file.txt":
			if entry.IsDir() {
				t.Error("file.txt reported as directory")
			}
			if entry.Type()&fs.ModeDir != 0 {
				t.Error("file.txt has directory type bit")
			}
		case "subdir":
			if !entry.IsDir() {
				t.Error("subdir not reported as directory")
			}
		}
	}
}

func TestReadDir_NotFound(t *testing.T) {
	osfs := New()
	_, err := osfs.ReadDir("/nonexistent/dir")
	if err == nil {
		t.Fatal("expected error for nonexistent directory")
	}
}

func TestEvalSymlinks_ResolvesLink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	osfs := New()
	resolved, err := osfs.EvalSymlinks(link)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	// On macOS TempDir itself may be a symlink, so compare resolved targets.
	wantReal, _ := filepath.EvalSymlinks(target)
	if resolved != wantReal {
		t.Errorf("resolved = %q, want %q", resolved, wantReal)
	}
}

func TestEvalSymlinks_NotFound(t *testing.T) {
	osfs := New()
	if _, err := osfs.EvalSymlinks("/nonexistent/symlink/path"); err == nil {
		t.Fatal("expected error for nonexistent path")
	}
}

func TestReadFileShared(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "save.dat")
	want := []byte("live save bytes")
	os.WriteFile(path, want, 0o644)

	got, err := ReadFileShared(path)
	if err != nil {
		t.Fatalf("ReadFileShared: %v", err)
	}
	if string(got) != string(want) {
		t.Errorf("content = %q, want %q", got, want)
	}
}

func TestReadFileShared_NotFound(t *testing.T) {
	_, err := ReadFileShared(filepath.Join(t.TempDir(), "missing"))
	if err == nil {
		t.Fatal("expected error for missing file")
	}
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) {
		t.Fatalf("expected *fs.PathError, got %T: %v", err, err)
	}
}

func TestReadFileIntoRejectsChangedSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Level.sav")
	if err := os.WriteFile(path, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{0, 2, 3, 4} {
		dst := make([]byte, size)
		err := New().ReadSave(t.Context(), path, dst, func(string) bool { return true })
		if (err == nil) != (size == 3) || (size == 3 && string(dst) != "abc") {
			t.Errorf("planned %d got %q, %v", size, dst, err)
		}
	}
}

func TestPayloadReadRejectsReplacedFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "Level.sav")
	target := filepath.Join(root, "unrelated")
	if err := os.WriteFile(target, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := New().ReadFile(path); err == nil {
		t.Error("followed replacement link")
	}
	if err := New().ReadSave(t.Context(), path, make([]byte, 1), func(string) bool { return true }); err == nil {
		t.Error("followed member link")
	}
}

func TestReadStopsBetweenChunks(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls, transferred := 0, 0
	err := readExact(ctx, func(b []byte) (int, error) {
		calls++
		transferred += len(b)
		cancel()
		return len(b), nil
	}, make([]byte, (1<<20)+1))
	if calls != 1 || transferred <= 0 || transferred > 1<<20 || !errors.Is(err, context.Canceled) {
		t.Fatalf("reads=%d bytes=%d err=%v", calls, transferred, err)
	}
}

func TestReadRejectsRedirectedParent(t *testing.T) {
	allowed, outside := t.TempDir(), t.TempDir()
	path := filepath.Join(allowed, "save")
	if err := os.Symlink(outside, path); err != nil {
		t.Skip(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "x"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	dst := make([]byte, 1)
	err := New().ReadSave(t.Context(), filepath.Join(path, "x"), dst, func(name string) bool { return strings.HasPrefix(name, allowed+string(filepath.Separator)) })
	if !errors.Is(err, fs.ErrPermission) || dst[0] != 0 {
		t.Fatalf("read escaped root %v %v", err, dst)
	}
}

func TestReadExactFailureBoundaries(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := New().ReadSave(ctx, filepath.Join(t.TempDir(), "missing"), nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled before open: %v", err)
	}
	for _, tc := range []struct {
		name      string
		size      int
		n         int
		err, want error
	}{
		{"stalled", 1, 0, nil, io.ErrNoProgress},
		{"end probe denied", 0, 0, fs.ErrPermission, fs.ErrPermission},
		{"final byte with EOF", 1, 1, io.EOF, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := readExact(t.Context(), func([]byte) (int, error) { return tc.n, tc.err }, make([]byte, tc.size))
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
		})
	}
}
