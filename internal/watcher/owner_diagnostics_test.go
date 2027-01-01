package watcher

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
