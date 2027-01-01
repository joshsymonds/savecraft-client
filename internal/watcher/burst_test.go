package watcher

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
)

func TestStalledBurst(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed-%t", mixed), func(t *testing.T) {
			w, dir := newOwnerWatcher(t, testDebounce), t.TempDir()
			seen := map[string]bool{}
			allow := func(path string) bool {
				seen[path] = true // Owner predicates run under w.mu.
				return filepath.Ext(path) == ".d2s"
			}
			if err := w.AddOwner(dir, "file", daemon.WatchFilter{Allow: allow}); err != nil {
				t.Fatal(err)
			}
			want := map[string]bool{}
			data := make([]byte, 1<<20)
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			for i := range 16 {
				ext := ".tmp"
				if mixed && i%2 == 0 {
					ext = ".d2s"
				}
				path := filepath.Join(dir, fmt.Sprint(i)+ext)
				if ext == ".d2s" {
					want[path] = true
				}
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			deadline := time.Now().Add(3 * time.Second)
			for {
				w.mu.Lock()
				observed, pending := len(seen), len(w.pending)
				w.mu.Unlock()
				if observed == 16 && pending == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("observed %d/16 paths, %d pending", observed, pending)
				}
				time.Sleep(time.Millisecond)
			}
			runtime.ReadMemStats(&after)
			// Create and Write may span two legitimate debounce windows.
			missing := maps.Clone(want)
			queued, n := 0, len(w.events)
			for range n {
				ev := <-w.events
				if !want[ev.Path] {
					t.Errorf("unexpected notification %s", ev.Path)
				}
				delete(missing, ev.Path)
				queued += len(ev.Data)
			}
			if len(missing) > 0 {
				t.Fatalf("missing events %v", missing)
			}
			t.Logf(
				"events=%d payload=%d allocated=%d heap=%d",
				n,
				queued,
				after.TotalAlloc-before.TotalAlloc,
				after.HeapAlloc,
			)
			if status, err := os.ReadFile("/proc/self/status"); err == nil {
				for line := range strings.SplitSeq(string(status), "\n") {
					if strings.HasPrefix(line, "VmHWM:") {
						t.Log(line)
					}
				}
			}
			if queued != 0 {
				t.Errorf("stalled watcher queued %d bytes before admission", queued)
			}
		})
	}
}

func TestWatchOverflowIsNonblockingAndVisible(t *testing.T) {
	w, dir := newTestWatcher(t)
	w.mu.Lock()
	w.debounce = time.Hour
	w.mu.Unlock()
	for i := range maxPendingPaths + 1 {
		w.scheduleFileDebounce(filepath.Join(dir, fmt.Sprint(i)), daemon.FileModify)
	}
	select {
	case err := <-w.Errors():
		if !errors.Is(err, fsnotify.ErrEventOverflow) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("overflow disappeared")
	}
	if len(w.timers) != maxPendingPaths || len(w.events) != 0 {
		t.Fatal("wrong timer bound")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range cap(w.events) + 2 {
			w.emit(daemon.FileEvent{Path: dir})
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("emit blocked")
	}
	select {
	case <-w.Errors():
	default:
		t.Fatal("full event queue blocked or lost overflow")
	}
}

func TestMemberAdmissionBeforeRootEvent(t *testing.T) {
	w, root := newOwnerWatcher(t, testDebounce), newPlayersTree(t)
	if err := w.AddOwner(root, "world", playersFilter(root)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "Players", "autosave.tmp")
	// Feed the handler synchronously. A delayed negative event must
	// never satisfy the positive root assertion below.
	for _, op := range []fsnotify.Op{fsnotify.Create, fsnotify.Write, fsnotify.Remove} {
		w.handleFSEvent(fsnotify.Event{Name: path, Op: op})
		w.mu.Lock()
		scheduled := w.dirUnitTimers[root] != nil || len(w.timers) != 0 || len(w.events) != 0
		w.mu.Unlock()
		if scheduled {
			t.Fatalf("%s on temporary file scheduled work", op)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "Players", "x.sav"), []byte("save"), 0600); err != nil {
		t.Fatal(err)
	}
	if ev := waitForEvent(t, w.Events()); ev.Path != root {
		t.Fatal(ev)
	}
}

func TestWatcherPropagatesNativeAndDynamicFailures(t *testing.T) {
	w, root := newDirectoryUnitWatcher(t, nil)
	w.inner.Errors <- fsnotify.ErrEventOverflow
	select {
	case err := <-w.Errors():
		if !errors.Is(err, fsnotify.ErrEventOverflow) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("native error dropped")
	}
	w.registration.Lock()
	w.addWatch = func(string) error { return os.ErrPermission }
	w.registration.Unlock()
	child := filepath.Join(root, "Instances")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-w.Errors():
		if !errors.Is(err, os.ErrPermission) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("dynamic registration failure dropped")
	}
	w.registration.Lock()
	w.addWatch = w.inner.Add
	w.registration.Unlock()
	if err := w.AddDirectoryUnit(root, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(child, "new.sav"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if ev := waitForEvent(t, w.Events()); ev.Path != root {
		t.Fatal(ev)
	}
}

func TestRemoveCancelsPendingAndFilter(t *testing.T) {
	w, dir := newOwnerWatcher(t, time.Hour), t.TempDir()
	if err := w.AddOwner(dir, "file", daemon.WatchFilter{Allow: func(string) bool { return true }}); err != nil {
		t.Fatal(err)
	}
	w.scheduleFileDebounce(filepath.Join(dir, "save"), daemon.FileCreate)
	if err := w.Remove(dir); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) != 0 || len(w.owners) != 0 {
		t.Fatal("retained obsolete state")
	}
}

func TestMemberSubtreeRegistration(t *testing.T) {
	w, root := newOwnerWatcher(t, testDebounce), newPlayersTree(t)
	players := filepath.Join(root, "Players")
	other := filepath.Join(root, "Logs")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	if err := w.AddOwner(root, "world", playersFilter(root)); err != nil {
		t.Fatal(err)
	}
	w.handleRemove(other)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.dirUnitRootOf[players] != root || w.dirUnitRootOf[other] != "" || w.dirUnitTimers[root] != nil {
		t.Fatal("irrelevant subtree registered or scheduled")
	}
}

func TestFailedDirectoryAdditionPreservesPlainWatch(t *testing.T) {
	w, root := newTestWatcher(t)
	if err := w.AddOwner(root, "file", daemon.WatchFilter{
		Allow: func(path string) bool { return filepath.Ext(path) == ".d2s" },
	}); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(root, "World")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	w.registration.Lock()
	w.addWatch = func(dir string) error {
		if dir == child {
			return os.ErrPermission
		}
		return w.inner.Add(dir)
	}
	w.registration.Unlock()
	err := w.AddOwner(root, "world", daemon.WatchFilter{
		Allow:   func(path string) bool { return filepath.Ext(path) == ".bin" },
		Subtree: func(string) bool { return true },
	})
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected child watch failure, got %v", err)
	}
	path := filepath.Join(root, "Hero.d2s")
	if err := os.WriteFile(path, []byte("hero"), 0600); err != nil {
		t.Fatal(err)
	}
	if ev := waitForEvent(t, w.Events()); ev.Path != path {
		t.Fatalf("lost file notification: %v", ev)
	}
}

func TestOwnerDebounceAndOverflow(t *testing.T) {
	w, root := newTestWatcher(t)
	w.mu.Lock()
	w.debounce = time.Hour
	w.mu.Unlock()
	for _, id := range []string{"one", "two"} {
		err := w.AddOwner(root, id, daemon.WatchFilter{
			Allow:   func(path string) bool { return filepath.Base(path) == id },
			Subtree: func(string) bool { return true },
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	fire := func() {
		t.Helper()
		w.mu.Lock()
		timer := w.dirUnitTimers[root]
		generation := w.dirUnitGenerations[root]
		w.mu.Unlock()
		if timer == nil || !timer.Stop() {
			t.Fatal("expected directory timer")
		}
		w.fireDirectoryUnitEvent(root, generation)
	}
	write := func(name string) { w.scheduleFileDebounce(filepath.Join(root, name), daemon.FileModify) }
	for range cap(w.events) {
		w.emit(daemon.FileEvent{Path: "busy"})
	}
	write("one")
	fire()
	select {
	case <-w.Errors():
	default:
		t.Fatal("missing overflow signal")
	}
	for range cap(w.events) {
		<-w.events
	}
	write("two")
	fire()
	if len(w.events) != 1 {
		t.Fatal("overflow suppressed future notices")
	}
	<-w.events
	if got := w.TakeDirectoryChanges(root); len(got) != 1 || !got["two"] {
		t.Fatalf("unexpected owners after overflow %v", got)
	}
	write("one")
	write("two")
	fire()
	if ev := waitForEvent(t, w.Events()); ev.Path != root {
		t.Fatal(ev)
	}
	if got := w.TakeDirectoryChanges(root); len(got) != 2 || !got["one"] || !got["two"] {
		t.Fatalf("lost coalesced changes %v", got)
	}
}
