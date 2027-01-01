package daemon

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

type transientStat struct {
	timedSlots
	fail     string
	metadata map[string]fs.FileInfo
}

func (s *transientStat) Stat(path string) (fs.FileInfo, error) {
	if path == s.fail {
		s.fail = ""
		return nil, errors.New("busy")
	}
	if info := s.metadata[path]; info != nil {
		return slotInfo{info, s.times[path]}, nil
	}
	return s.timedSlots.Stat(path)
}

// Keep real Linux inode and change times under the controlled slot mtimes.
// Otherwise reconciliation schedules both slots and never merges a queued peer.
func (s *transientStat) useReusableMetadata(t *testing.T, d *Daemon, paths ...string) {
	t.Helper()
	dir := t.TempDir()
	s.metadata = make(map[string]fs.FileInfo)
	for _, path := range paths {
		s.times[path] = s.times[path].Add(123456789 * time.Nanosecond)
		name := filepath.Join(dir, filepath.Base(path))
		for attempt := 0; ; attempt++ {
			if err := os.WriteFile(name, s.files[path], 0o600); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(name)
			if err != nil {
				t.Fatal(err)
			}
			s.metadata[path] = info
			if _, _, reusable := d.stamp(filepath.Dir(path), []string{filepath.Base(path)}); reusable {
				break
			}
			// A fine-grained ctime can land exactly on a millisecond.
			if attempt == 3 {
				t.Fatalf("cannot obtain reusable metadata for %s", path)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestDeliverySlotPriority(t *testing.T) {
	const a = "/saves/d2r/A.d2s"
	const b = "/saves/d2r/B.d2s"
	for _, tc := range []string{
		"live", "live during cleanup", "incremental newest", "incremental challenger",
		"timestamp advances", "timestamp regresses", "retry", "restat",
	} {
		t.Run(tc, func(t *testing.T) {
			times := map[string]time.Time{a: time.Unix(3, 0), b: time.Unix(2, 0)}
			files := &transientStat{timedSlots: timedSlots{d2rFS(), times}}
			files.dirs["/saves/d2r"] = []string{"A.d2s", "B.d2s"}
			files.files[a], files.files[b] = []byte("turn3"), []byte("turn2")
			ws := newFakeWSClient()
			ws.isConnected = true
			runner := &slotRunner{shared: true}
			d := New(d2rConfig(), files, newFakeWatcher(), runner, ws, nil, nil, testLogger())
			q := &fileQueue{jobs: make(map[gamePath]fileJob)}
			d.work = q
			drain := func() {
				for q.order.Len() > 0 {
					d.processFile(t.Context(), q.pop())
				}
			}
			live := func(path string) { d.handleFileEvent(t.Context(), FileEvent{Path: path, Op: FileModify}) }
			want := "turn3"
			switch tc {
			case "incremental newest", "incremental challenger":
				if runtime.GOOS == linuxOS {
					files.useReusableMetadata(t, d, a, b)
				}
				d.announceOnline(t.Context())
				path := a
				if tc == "incremental challenger" {
					path = b
				}
				want = "turn4"
				files.files[path], times[path] = []byte(want), time.Unix(4, 123456789)
				d.reconcile(t.Context())
			case "timestamp advances", "timestamp regresses":
				if tc == "timestamp advances" {
					times[a] = time.Unix(1, 0)
				}
				files.dirs["/saves/d2r"] = []string{"A.d2s"}
				d.announceOnline(t.Context())
				drain()
				confirmDelivery(t, d, ws, 0)
				files.dirs["/saves/d2r"] = append(files.dirs["/saves/d2r"], "B.d2s")
				if tc == "timestamp regresses" {
					times[a] = time.Unix(1, 0)
					live(a)
					drain()
					d.announceOnline(t.Context())
					drain()
					if got := confirmDelivery(t, d, ws, 1); got.Summary != "turn2" {
						t.Fatal("historical mtime blocked new winner")
					}
					return
				}
				times[a] = time.Unix(3, 0)
				live(a)
				live(b)
			case "live":
				d.announceOnline(t.Context())
				live(a)
			case "live during cleanup":
				d.watchedDirs["/saves/removed"] = map[string]bool{"d2r": true}
				d.watcher = onWatchRemoval{d.watcher, func() {
					live(b)
					drain()
				}}
				d.announceOnline(t.Context())
				if countEventType(ws, "pushSave") == 0 {
					t.Fatal("no worker progress during native watch cleanup")
				}
			default:
				times[a] = time.Unix(1, 0)
				d.announceOnline(t.Context())
				bad := q.pop()
				d.runner = &fakeRunner{errors: map[string]error{"d2r": errors.New("busy")}}
				d.processFile(t.Context(), bad)
				d.runner = runner
				times[a] = time.Unix(3, 0)
				drain()
				confirmDelivery(t, d, ws, 0)
				live(a)
				drain()
				d.announceOnline(t.Context())
				d.retrySaves(t.Context())
				if tc == "restat" {
					files.fail = b
				}
			}
			drain()
			n := countEventType(ws, "pushSave")
			if n != 1 || ws.sentProto("pushSave", 0).GetPushSave().Summary != want {
				t.Fatalf("expected only %s, got %d pushes", want, n)
			}
		})
	}
}

func TestDirectorySlotPriority(t *testing.T) {
	f := newSyncFixture("palworld")
	parent := filepath.Dir(f.path)
	other := filepath.Join(parent, "SAVEID2")
	f.fs.dirs[parent] = append(f.fs.dirs[parent], "SAVEID2")
	f.fs.dirs[other] = []string{"Level.sav"}
	sibling := filepath.Join(other, "Level.sav")
	f.fs.files[sibling] = []byte("old")
	times := map[string]time.Time{f.member: time.Unix(3, 0), sibling: time.Unix(2, 0)}
	f.d.fs = timedSlots{f.fs, times}
	f.d.announceOnline(t.Context())
	if n := countEventType(f.ws, "pushSave"); n != 1 {
		t.Fatalf("sent %d competing snapshots", n)
	}
	if p := f.persist(t, 0, true); p.FileName != filepath.Base(f.path) {
		t.Fatal("older world won")
	}
	f.d.announceOnline(t.Context())
	if n := countEventType(f.ws, "pushSave"); n != 1 {
		t.Fatal("reconnect replayed older world")
	}
	times[sibling] = time.Unix(4, 0)
	f.d.announceOnline(t.Context())
	if p := f.persist(t, 1, true); p.FileName != filepath.Base(other) {
		t.Fatal("newest member lost")
	}
}
