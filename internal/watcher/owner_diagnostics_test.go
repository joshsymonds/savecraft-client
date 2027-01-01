package watcher

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fsnotify/fsnotify"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
)

type watchProbeError struct{ calls int }

func (e *watchProbeError) Error() string {
	e.calls++
	return "CANARY-native-error"
}

func TestAddOwnerDoesNotFormatRegistrationFailure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "CANARY-saves")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	w := newOwnerWatcher(t, testDebounce)
	probe := &watchProbeError{}
	w.addWatch = func(string) error { return probe }

	err := w.AddOwner(root, "game", daemon.WatchFilter{Allow: func(string) bool { return true }})
	checkWatchFailure(t, err, probe)
	checkWatchFailure(t, w.Add(root), probe)
	w.report(probe)
	select {
	case reported := <-w.Errors():
		checkWatchFailure(t, reported, probe)
	default:
		t.Fatal("missing watch error")
	}
	if err = w.Remove(root); !errors.Is(err, fsnotify.ErrNonExistentWatch) || strings.Contains(err.Error(), "CANARY") {
		t.Error("expected a private missing-watch error")
	}
}

func checkWatchFailure(t *testing.T, err error, probe *watchProbeError) {
	t.Helper()
	if !errors.Is(err, probe) {
		t.Fatal("lost native registration error")
	}
	if probe.calls != 0 {
		t.Fatalf("native Error() calls during registration = %d, want 0", probe.calls)
	}
	if strings.Contains(err.Error(), "CANARY") || probe.calls != 0 {
		t.Error("registration error includes the path or formats the cause")
	}
}

func TestAddOwnerDoesNotFormatDirectoryWalkFailure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "CANARY-missing")
	w := newOwnerWatcher(t, testDebounce)
	err := w.AddOwner(root, "world", playersFilter(root))
	checkWalkFailure(t, err, root)
	checkWalkFailure(t, w.AddDirectoryUnit(root, nil), root)
}

func checkWalkFailure(t *testing.T, err error, root string) {
	t.Helper()
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("lost missing directory error")
	}
	pathErr, ok := errors.AsType[*fs.PathError](errors.Unwrap(err))
	if !ok || pathErr.Path != root {
		t.Fatal("lost original directory path error")
	}
	// An outer safe message can hide a path formatted earlier in the walk.
	for errors.Is(errors.Unwrap(err), pathErr) {
		if strings.Contains(err.Error(), "CANARY") {
			t.Fatal("directory walk formatted the missing path")
		}
		err = errors.Unwrap(err)
	}
}
