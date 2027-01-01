package watcher

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/sys/unix"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
)

func TestAddDirectoryUnit_MemberWrite_SkipsPerFileHashRead(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "Level.sav")
	if err := os.WriteFile(path, []byte("level"), 0600); err != nil {
		t.Fatal(err)
	}
	w := newOwnerWatcher(t, time.Hour)
	if err := w.AddOwner(root, "world", daemon.WatchFilter{
		Allow:   func(name string) bool { return name == path },
		Subtree: func(string) bool { return true },
	}); err != nil {
		t.Fatal(err)
	}

	// Observe actual payload access independently of the debounced event.
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if _, err = unix.InotifyAddWatch(fd, path, unix.IN_OPEN|unix.IN_ACCESS); err != nil {
		t.Fatal(err)
	}
	w.handleFSEvent(fsnotify.Event{Name: path, Op: fsnotify.Write})
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.changes[root]["world"] || w.dirUnitTimers[root] == nil || len(w.timers) != 0 {
		t.Fatal("member write did not schedule just the world")
	}
	var buf [unix.SizeofInotifyEvent]byte
	if n, readErr := unix.Read(fd, buf[:]); !errors.Is(readErr, unix.EAGAIN) {
		t.Fatalf("expected no member opens or reads, got %d inotify bytes, err %v", n, readErr)
	}
}

func TestMovedWorldReleasesDescendants(t *testing.T) {
	base := t.TempDir()
	w := newOwnerWatcher(t, testDebounce)
	for i := range 3 {
		root := filepath.Join(base, fmt.Sprintf("world%d", i))
		if err := os.MkdirAll(filepath.Join(root, "Players"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := w.AddOwner(root, "world", playersFilter(root)); err != nil {
			t.Fatal(err)
		}
		if got := w.inner.WatchList(); len(got) != 2 {
			t.Fatalf("expected root and Players watches, got %v", got)
		}
		if err := os.Rename(root, root+"-backup"); err != nil {
			t.Fatal(err)
		}
		if ev := waitForEvent(t, w.Events()); ev.Path != root || ev.Op != daemon.FileRemove {
			t.Fatalf("expected world removal, got %v", ev)
		}
		w.ForgetOwner(root, "world")
		if err := w.Remove(root); err != nil {
			t.Fatal(err)
		}
		if got := w.inner.WatchList(); len(got) != 0 {
			t.Fatalf("retained watches after move: %v", got)
		}
	}
}
