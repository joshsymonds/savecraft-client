package watcher

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
)

func newOwnerWatcher(t *testing.T, debounce time.Duration) *FSWatcher {
	t.Helper()
	w, err := New(WithDebounceDuration(debounce))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return w
}

func playersFilter(root string) daemon.WatchFilter {
	players := filepath.Join(root, "Players")
	return daemon.WatchFilter{
		Subtree: func(dir string) bool { return dir == players },
		Allow: func(path string) bool {
			return filepath.Dir(path) == players && filepath.Ext(path) == ".sav"
		},
	}
}

func newPlayersTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "Players"), 0700); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestNestedPlainOwner(t *testing.T) {
	for _, order := range [][2]string{{"world", "file"}, {"file", "world"}} {
		t.Run(order[0]+"-first", func(t *testing.T) {
			root := newPlayersTree(t)
			players := filepath.Join(root, "Players")
			w := newOwnerWatcher(t, testDebounce)
			for _, id := range order {
				dir, filter := root, playersFilter(root)
				if id == "file" {
					dir = players
					filter = daemon.WatchFilter{Allow: func(path string) bool { return filepath.Ext(path) == ".d2s" }}
				}
				if err := w.AddOwner(dir, id, filter); err != nil {
					t.Fatal(err)
				}
			}

			hero := filepath.Join(players, "Hero.d2s")
			if err := os.WriteFile(hero, []byte("hero"), 0600); err != nil {
				t.Fatal(err)
			}
			if ev := waitForEvent(t, w.Events()); ev.Path != hero || ev.Op == daemon.FileRemove {
				t.Fatalf("expected plain save, got %v", ev)
			}
			if err := os.Remove(hero); err != nil {
				t.Fatal(err)
			}
			// Create and Write can span debounce windows.
			for {
				ev := waitForEvent(t, w.Events())
				if ev.Path != hero {
					t.Fatalf("unexpected event for plain save: %v", ev)
				}
				if ev.Op == daemon.FileRemove {
					break
				}
			}

			// The remaining owner still needs the shared native watch.
			next := filepath.Join(players, "Next.d2s")
			drop, want := root, next
			if order[0] == "file" {
				next = filepath.Join(players, "Player.sav")
				drop, want = players, root
			}
			w.ForgetOwner(drop, order[0])
			if err := w.Remove(drop); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(next, []byte("next"), 0600); err != nil {
				t.Fatal(err)
			}
			if ev := waitForEvent(t, w.Events()); ev.Path != want {
				t.Fatalf("remaining owner expected %s, got %v", want, ev)
			}
		})
	}
}

func TestNestedEditMatchesBothOwners(t *testing.T) {
	root := newPlayersTree(t)
	players := filepath.Join(root, "Players")
	w := newOwnerWatcher(t, time.Hour)
	if err := w.AddOwner(root, "world", playersFilter(root)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(players, "Player.sav")
	file := daemon.WatchFilter{Allow: func(name string) bool { return name == path }}
	if err := w.AddOwner(players, "file", file); err != nil {
		t.Fatal(err)
	}
	w.scheduleFileDebounce(path, daemon.FileModify)
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.changes[root]["world"] || w.dirUnitTimers[root] == nil || w.timers[path] == nil {
		t.Fatal("expected independent root and file debounce timers")
	}
}
