package daemon

import (
	"context"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

type enrollmentStat struct {
	*fakeFS
	path string
	wait func()
}

func (s enrollmentStat) Stat(path string) (fs.FileInfo, error) {
	if path == s.path {
		s.wait()
	}
	return s.fakeFS.Stat(path)
}

func TestEnrollmentDisabledPathSkipsLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("d2r")
		d := f.d
		d.ws = &rotatingConnection{f.ws, 1}
		d.handleSourceLinked(t.Context(), "first")
		root := filepath.Join(filepath.Dir(f.path), "disabled")
		f.fs.dirs[root] = nil
		release := make(chan struct{})
		d.fs = enrollmentStat{f.fs, root, func() { <-release }}
		go d.handleConfigUpdate(t.Context(), &pb.ConfigUpdate{Games: map[string]*pb.GameConfig{
			"other": {SavePath: root, Enabled: false},
		}})
		synctest.Wait()
		f.edit("B")
		f.event(t)
		retired := len(d.watchedDirs) == 0 && countEventType(f.ws, "configResult") == 1
		close(release)
		synctest.Wait()
		if !retired || countEventType(f.ws, "pushSave") != 0 || !configResultGame(t, f.ws, "other").Success {
			t.Fatalf("disabled lookup delayed retirement, events %v", f.ws.sentEventTypes())
		}
	})
}

func TestEnrollmentDisableDuringWatchRemoval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("palworld")
		d := f.d
		d.ws = &rotatingConnection{f.ws, 1}
		d.handleSourceLinked(t.Context(), "first")
		parent := filepath.Dir(f.path)
		other := filepath.Join(parent, "SAVEID2")
		f.fs.dirs[parent] = append(f.fs.dirs[parent], "SAVEID2")
		f.fs.dirs[other] = nil
		d.scanGame(t.Context(), f.game, d.cfg.Games[f.game], false)
		if d.monitoring[f.game].watched != 2 || countEventType(f.ws, "watching") != 1 {
			t.Fatal("expected two initial roots")
		}
		f.fs.dirs[parent] = f.fs.dirs[parent][:1]
		delete(f.fs.dirs, other)
		release := make(chan struct{})
		d.watcher = onWatchRemoval{d.watcher, func() { <-release }}
		d.startSweeps(t.Context())
		go d.reconcile(t.Context())
		synctest.Wait()
		if d.monitoring[f.game].watched != 1 {
			t.Error("expected one root after inventory commit")
		}
		d.handleConfigUpdate(t.Context(), &pb.ConfigUpdate{Games: map[string]*pb.GameConfig{f.game: {}}})
		if !configResultGame(t, f.ws, f.game).Success || d.Status().Games[f.game].Watching {
			t.Error("disable failed")
		}
		close(release)
		synctest.Wait()
		if countEventType(f.ws, "watching") != 1 {
			t.Fatalf("retired sweep reported coverage after disable: %v", f.ws.sentEventTypes())
		}
	})
}

func coldEnrollment(t *testing.T, cached bool) (*syncFixture, *rotatingConnection) {
	t.Helper()
	f := newSyncFixture("d2r")
	d := f.d
	socket := &rotatingConnection{f.ws, 1}
	d.ws = socket
	d.configDir, d.cfg.SourceUUID = t.TempDir(), "synthetic"
	d.allowedSaveRoots = testAllSaveRoots()
	if cached {
		if err := saveConfigCache(d.configDir, d.cfg.SourceUUID, d.cfg.Games); err != nil {
			t.Fatal(err)
		}
	}
	clear(d.cfg.Games)
	clear(d.watchedDirs)
	d.hasAnnounced = false
	d.loadCachedConfig(t.Context())
	d.announceOnline(t.Context())
	return f, socket
}

func TestEnrollmentUnconfirmedWithoutCache(t *testing.T) {
	f, socket := coldEnrollment(t, false)
	d := f.d
	update := enrollmentCommand(filepath.Dir(f.path)).GetConfigUpdate()
	d.handleConfigUpdate(t.Context(), update)
	if !d.cfg.Games[f.game].Enabled || countEventType(f.ws, "pushSave") != 0 {
		t.Error("expected local enrollment awaiting the account")
	}
	f.ws.sent = nil
	socket.generation++
	d.announceOnline(t.Context())
	d.handleSourceLinked(t.Context(), "second")
	f.event(t)
	if countEventType(f.ws, "pushSave") != 0 {
		t.Fatal("first socket's unconfirmed enrollment uploaded on the second")
	}
	d.handleConfigUpdate(t.Context(), update)
	f.persist(t, 0, true)
}

func TestEnrollmentQueuedAcrossRepair(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, socket := coldEnrollment(t, false)
		d := f.d
		d.handleSourceLinked(t.Context(), "first")
		d.handleConfigUpdate(t.Context(), &pb.ConfigUpdate{})
		f.ws.sent = nil
		d.prepared = make(chan func(context.Context))
		release := make(chan struct{})
		root := filepath.Dir(f.path)
		started := make(chan struct{})
		d.fs = enrollmentStat{f.fs, root, sync.OnceFunc(func() {
			close(started)
			<-release
		})}
		update := enrollmentCommand(root).GetConfigUpdate()
		d.handleConfigUpdate(t.Context(), update)
		<-started
		done := make(chan error, 1)
		go func() {
			_, _, err := d.RequestUnlink(t.Context())
			done <- err
		}()
		synctest.Wait()
		d.handleRefreshLinkCodeResult(t.Context(), &pb.RefreshLinkCodeResult{
			LinkCode: "123456", ExpiresAt: timestamppb.New(time.Now().Add(time.Hour)),
		})
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		d.handleSourceLinked(t.Context(), "second")
		close(release)
		(<-d.prepared)(t.Context())
		if socket.Session() != 1 || len(d.cfg.Games) != 0 || len(loadConfigCache(d.configDir, d.cfg.SourceUUID)) != 0 ||
			countEventType(f.ws, "configResult") != 0 || countEventType(f.ws, "pushSave") != 0 {
			t.Fatalf("old account's command survived re-pairing: %v", f.ws.sentEventTypes())
		}
		d.handleConfigUpdate(t.Context(), update)
		(<-d.prepared)(t.Context())
		f.persist(t, 0, true)
	})
}

func TestEnrollmentCachedInventoryWaits(t *testing.T) {
	for _, order := range []string{"disabled", "link first", "config first"} {
		t.Run(order, func(t *testing.T) {
			f, _ := coldEnrollment(t, true)
			d := f.d
			if !d.Status().Games[f.game].Watching || len(d.monitoring[f.game].stamps) != 1 {
				t.Fatal("missing cached local inventory")
			}
			check := func(want int) {
				t.Helper()
				for _, name := range []string{"scanStarted", "scanCompleted", "gameDetected", "watching", "pushSave"} {
					if countEventType(f.ws, name) != want {
						t.Fatalf("want %d %s, got %v", want, name, f.ws.sentEventTypes())
					}
				}
			}
			check(0)
			if order == "config first" {
				f.configureSaves(t)
			} else {
				d.handleSourceLinked(t.Context(), "second")
			}
			d.reconcile(t.Context())
			check(0)
			switch order {
			case "disabled":
				d.handleConfigUpdate(t.Context(), &pb.ConfigUpdate{})
				check(0)
				return
			case "config first":
				d.handleSourceLinked(t.Context(), "second")
			default:
				f.configureSaves(t)
			}
			check(1)
		})
	}
}

func TestEnrollmentUnchangedFilterWork(t *testing.T) {
	excluded := make([]string, 2000)
	for i := range excluded {
		excluded[i] = strconv.Itoa(i)
	}
	for limit, other := range map[int][]string{0: excluded, len(excluded): slices.Clone(excluded)} {
		calls := 0
		same := equalSet(excluded, other, func(a, b string) bool {
			calls++
			return strings.EqualFold(a, b)
		})
		if !same || calls > limit {
			t.Fatalf("unchanged filters needed %d comparisons, limit %d", calls, limit)
		}
	}
}
