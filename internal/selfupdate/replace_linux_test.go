//go:build linux

package selfupdate

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
)

func deviceOf(t *testing.T, path string) uint64 {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return uint64(st.Dev) //nolint:unconvert // Dev is int32 on some platforms
}

// The update is downloaded under the data dir (~/.local/share/savecraft/...)
// while the binary lives elsewhere (~/.local/bin, or a Steam Deck's separate
// mount): a bare rename fails with EXDEV. Prod 2026-08-18: three Linux
// daemons failing "replace binary: rename ...: invalid cross-device link" on
// every reconnect. Replacement must survive crossing filesystems.
func TestReplaceBinary_AcrossFilesystems(t *testing.T) {
	shm := "/dev/shm"
	if _, err := os.Stat(shm); err != nil {
		t.Skip("no /dev/shm on this host")
	}
	targetDir := t.TempDir()
	if deviceOf(t, shm) == deviceOf(t, targetDir) {
		t.Skip("/dev/shm and TMPDIR are on the same filesystem; cannot exercise EXDEV")
	}
	// Deliberately not t.TempDir(): it must sit on a different filesystem.
	srcDir, err := os.MkdirTemp(shm, "savecraft-update-") //nolint:usetesting // cross-device fixture
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(srcDir) })

	newBinary := filepath.Join(srcDir, "daemon-update.tmp")
	if err := os.WriteFile(newBinary, []byte("new-daemon-v2"), 0o600); err != nil {
		t.Fatalf("write new: %v", err)
	}
	binaryPath := filepath.Join(targetDir, "savecraft-daemon")
	if err := os.WriteFile(binaryPath, []byte("old-daemon"), 0o700); err != nil {
		t.Fatalf("write old: %v", err)
	}

	if err := replaceBinary(newBinary, binaryPath); err != nil {
		t.Fatalf("replaceBinary across filesystems: %v", err)
	}
	got, err := os.ReadFile(binaryPath)
	if err != nil {
		t.Fatalf("read replaced: %v", err)
	}
	if string(got) != "new-daemon-v2" {
		t.Fatalf("content = %q, want new-daemon-v2", got)
	}
	info, err := os.Stat(binaryPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("replaced binary is not executable: %v", info.Mode())
	}
	if _, err := os.Stat(newBinary); !os.IsNotExist(err) {
		t.Fatalf("downloaded temp file should be consumed, stat err = %v", err)
	}
}

func TestComponentConcurrentPublication(t *testing.T) {
	path := installFixture(t, "ready")
	original, err := os.Stat(path + stageSuffix)
	if err != nil {
		t.Fatal(err)
	}
	// An independent updater has its own mutex and cache but the same target.
	other := trayRelease(t, "4", "")
	pair, err := other.Check(t.Context(), "2", windowsPlatform)
	if err != nil {
		t.Fatal(err)
	}
	var r Restart
	if err = r.Prepare(path, true); err != nil {
		t.Fatal(err)
	}
	// The child mapped A. Even a complete, verified B must not replace its
	// stage before the parent publishes the image that signaled readiness.
	if err = other.Apply(t.Context(), pair.Daemon, path); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Errorf("expected busy stage while child mapped, got %v", err)
	}
	if retry, finishErr := r.Finish(); retry || finishErr != nil {
		t.Fatalf("handoff: %t %v", retry, finishErr)
	}
	live, err := os.Stat(path)
	if err != nil || !os.SameFile(original, live) || live.Mode().Perm()&0o100 == 0 {
		t.Fatalf("acknowledged child differs from published image: %v %v", live, err)
	}
	err = other.Apply(t.Context(), pair.Daemon, path)
	if err != nil || !matchesDigest(t.Context(), path+stageSuffix, pair.Daemon.SHA256) {
		t.Fatalf("retry after confirmation: %v", err)
	}
}

func TestComponentLockStorageFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon")
	if err := os.Mkdir(path+".update.lock", 0o700); err != nil {
		t.Fatal(err)
	}
	u := trayRelease(t, "3", "")
	pair, err := u.Check(t.Context(), "2", windowsPlatform)
	if err != nil {
		t.Fatal(err)
	}
	if err = u.Apply(t.Context(), pair.Daemon, path); !errors.Is(err, daemon.ErrUpdateStorage) {
		t.Fatalf("missing lock storage diagnostic: %v", err)
	}
}

func TestComponentStageReservation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon")
	seedPrevious(t, path)
	var r Restart
	a, b := trayRelease(t, "3", ""), trayRelease(t, "4", "")
	a.SetRestart(&r)
	first, err := a.Check(t.Context(), "2", windowsPlatform)
	if err != nil {
		t.Fatal(err)
	}
	second, err := b.Check(t.Context(), "2", windowsPlatform)
	if err != nil {
		t.Fatal(err)
	}
	// Signed, but deliberately not executable. Hold the reservation even
	// during the gap where the daemon may be attempting the tray update.
	if err = a.Apply(t.Context(), first.Daemon, path); err != nil {
		t.Fatal(err)
	}
	if err = b.Apply(t.Context(), second.Daemon, path); !errors.Is(err, syscall.EWOULDBLOCK) ||
		!matchesDigest(t.Context(), path+stageSuffix, first.Daemon.SHA256) {
		t.Fatalf("stage not reserved before launch: %v", err)
	}
	if err = r.Prepare(path, true); !errors.Is(err, syscall.ENOEXEC) {
		t.Fatalf("expected invalid image: %v", err)
	}
	assertPrevious(t, path)
	err = b.Apply(t.Context(), second.Daemon, path)
	if err != nil || !matchesDigest(t.Context(), path+stageSuffix, second.Daemon.SHA256) {
		t.Fatalf("retry after launch failure: %v", err)
	}
}
