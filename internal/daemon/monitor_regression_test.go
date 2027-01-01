package daemon

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/joshsymonds/savecraft-client/internal/osfs"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

func TestMonitorSharedOwnership(t *testing.T) {
	f := newSyncFixture("d2r")
	d := f.d
	d.allowedSaveRoots = testAllSaveRoots()
	cfg := d.cfg.Games[f.game]
	d.scanGame(t.Context(), f.game, cfg, false)
	other := GameConfig{SavePath: cfg.SavePath, Enabled: true, FileExtensions: []string{".sav"}}
	d.storeGameCfg("other", other)
	f.runner.results["other"] = newD2RState()
	f.runner.results["other"].Identity.GameID = "other"
	f.fs.dirs[cfg.SavePath] = append(f.fs.dirs[cfg.SavePath], "Other.sav")
	path := filepath.Join(cfg.SavePath, "Other.sav")
	f.fs.files[path] = []byte("other")
	d.scanGame(t.Context(), "other", other, false)
	otherKey := gamePath{"other", path}
	if !d.Status().Games["other"].Watching {
		t.Fatal("second game missed watch")
	}
	firstID, otherID := f.push(t, 0).GetPushId(), f.push(t, 1).GetPushId()
	first, second := d.pending[f.key()], d.pending[otherKey]
	if len(d.attempts) != 2 || first == nil || second == nil ||
		d.attempts[firstID] != first || d.attempts[otherID] != second {
		t.Fatal("expected one live upload per game")
	}
	d.handleConfigUpdate(t.Context(), &pb.ConfigUpdate{Games: map[string]*pb.GameConfig{
		"other": {
			SavePath: cfg.SavePath,
		},
		f.game: {Enabled: true, SavePath: cfg.SavePath, FileExtensions: cfg.FileExtensions},
	}})
	if !d.Status().Games[f.game].Watching || d.pending[f.key()] != first || d.attempts[firstID] != first {
		t.Fatal("disabled game retired its neighbor")
	}
	if d.pending[otherKey] != nil || d.attempts[otherID] != nil {
		t.Fatal("disabled game retained its upload")
	}
	f.persist(t, 0, true)
	f.edit("B")
	f.event(t)
	if d.pending[f.key()] == nil {
		t.Fatal("surviving watch lost event")
	}
}

func TestMonitorEnrollment(t *testing.T) {
	f := newSyncFixture("d2r")
	cfg := f.d.cfg.Games[f.game]
	f.event(t)
	next := cfg
	next.FileExtensions = []string{".D2S", ".d2s"}
	f.d.storeGameCfg(f.game, next)
	if f.d.pending[f.key()] == nil {
		t.Error("equivalent filter retired delivery")
	}
	next.Enabled = false
	f.d.storeGameCfg(f.game, next)
	before := f.fs.readFileCount
	f.d.scanGame(t.Context(), f.game, cfg, false)
	if f.fs.readFileCount != before || len(f.d.monitoring) != 0 {
		t.Fatal("obsolete plugin rescan read disabled save")
	}
}

func TestMonitorLostRemoval(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		f.d.scanGame(t.Context(), f.game, f.d.cfg.Games[f.game], false)
		f.persist(t, 0, true)
		f.fs.dirs[filepath.Dir(f.member)] = nil
		f.d.watchFailure(t.Context(), errors.New("overflow"))
		f.d.reconcile(t.Context())
		if len(f.d.lastPushedSectionHashes)+len(f.d.owners)+len(f.d.ownedSave) != 0 {
			t.Fatal("retained absent confirmed save")
		}
	})
}

func TestMonitorLostParkedRemoval(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		d := f.d
		d.scanGame(t.Context(), f.game, d.cfg.Games[f.game], false)
		f.persist(t, 0, true)
		f.fs.sizes = map[string]int64{f.member: 2 << 30}
		f.event(t)
		root := filepath.Dir(f.member)
		f.fs.dirs[root] = nil
		d.watchFailure(t.Context(), errors.New("overflow"))
		tree := &flakyTree{fakeFS: f.fs, denied: root, err: fs.ErrPermission}
		d.fs = tree
		d.reconcile(t.Context())
		if d.Status().Delivery.Failed != 1 || d.lastPushedSectionHashes[f.key()] == nil {
			t.Fatal("incomplete inventory lost parked failure or confirmation")
		}
		tree.err = nil
		d.reconcile(t.Context())
		if d.convertedFor != nil || d.convertedSections != nil {
			t.Error("removed confirmation retained converted sections")
		}
		if d.Status().Delivery != (DeliveryStatus{}) ||
			len(d.lastPushedSectionHashes)+len(d.owners)+len(d.ownedSave) != 0 {
			t.Fatalf("absent parked save retained after recovery: %+v", d.Status().Delivery)
		}
	})
}

type flakyTree struct {
	*fakeFS
	denied string
	err    error
	calls  int
}

func (fsys *flakyTree) ReadDir(path string) ([]fs.DirEntry, error) {
	if fsys.denied == path {
		fsys.calls++
		if fsys.err != nil {
			return nil, fsys.err
		}
	}
	return fsys.fakeFS.ReadDir(path)
}

func TestMonitorEnumeration(t *testing.T) {
	for _, failure := range []error{fs.ErrPermission, fs.ErrNotExist} {
		t.Run(failure.Error(), func(t *testing.T) {
			f := newSyncFixture("palworld")
			tree := &flakyTree{fakeFS: f.fs, denied: filepath.Join(f.path, "Players")}
			f.d.fs = tree
			q := &fileQueue{jobs: map[gamePath]fileJob{}}
			f.d.work = q
			f.d.scanGame(t.Context(), f.game, f.d.cfg.Games[f.game], false)
			tree.calls = 0
			tree.err = failure
			f.d.work = nil
			f.d.processFile(t.Context(), q.pop())
			if tree.calls == 0 {
				t.Fatal("worker missed injected Players enumeration failure")
			}
			if len(f.runner.calls) > 0 || f.d.DeliveryTitle() == deliveryConnected {
				t.Error("failed enumeration left upload invisible")
			}
			if errors.Is(failure, fs.ErrNotExist) && countEventType(f.ws, "parseFailed") != 0 {
				t.Error("rotation alarm")
			}
			for range maxRetries + 2 {
				f.tick(t, time.Minute)
			}
			calls := tree.calls
			f.tick(t, time.Hour)
			if calls > maxRetries+1 || tree.calls != calls {
				t.Fatal("unbounded enumeration")
			}
			tree.err = nil
			f.d.announceOnline(t.Context())
			f.persist(t, 0, true)
			f.checkSettled(t, "A")
		})
	}
}

func TestMonitorMemberScope(t *testing.T) {
	f := newSyncFixture("palworld")
	tree := &flakyTree{fakeFS: f.fs, denied: filepath.Join(f.path, "Logs"), err: fs.ErrPermission}
	f.fs.dirs[f.path] = append(f.fs.dirs[f.path], "Logs")
	f.fs.dirs[tree.denied] = nil
	f.d.fs = tree
	cfg := f.d.cfg.Games[f.game]
	f.d.scanGame(t.Context(), f.game, cfg, false)
	if tree.calls != 0 || len(f.runner.calls) != 1 {
		t.Error("visited unrelated tree")
	}
	cfg.ExcludeSaves = []string{filepath.Base(f.path)}
	f.d.storeGameCfg(f.game, cfg)
	f.d.fs = f.fs
	f.fs.readDirCalls = nil
	f.d.scanGame(t.Context(), f.game, cfg, false)
	if slices.Contains(f.fs.readDirCalls, f.path) || f.d.Status().Games[f.game].FilesMonitored != 0 {
		t.Fatal("visited excluded world")
	}
}

func TestMonitorReplacement(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "Hero.d2s")
	write := func(value string) {
		tmp := file + ".tmp"
		if err := os.WriteFile(tmp, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		fixed := time.Unix(1700000000, 0)
		if err := os.Chtimes(tmp, fixed, fixed); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, file); err != nil {
			t.Fatal(err)
		}
	}
	write("A")
	f := newSyncFixture("d2r")
	f.d.fs = osfs.New()
	f.d.allowedSaveRoots = []string{dir}
	cfg := f.d.cfg.Games[f.game]
	cfg.SavePath = dir
	f.d.storeGameCfg(f.game, cfg)
	f.d.scanGame(t.Context(), f.game, cfg, false)
	f.persist(t, 0, true)
	if len(f.runner.calls) != 1 || string(f.runner.calls[0].SaveBytes) != "A" {
		t.Fatal("expected initial parser input A")
	}
	write("B")
	f.edit("B")
	f.d.reconcile(t.Context())
	if len(f.runner.calls) != 2 || string(f.runner.calls[1].SaveBytes) != "B" {
		t.Fatal("expected replacement parser input B")
	}
	f.persist(t, 1, true)
}

func TestMonitorRedirectedRoot(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		f.d.allowedSaveRoots = []string{filepath.FromSlash("/saves")}
		q := &fileQueue{jobs: map[gamePath]fileJob{}}
		f.d.work = q
		f.d.scanGame(t.Context(), f.game, f.d.cfg.Games[f.game], false)
		root := filepath.Dir(f.member)
		f.fs.symlinks = map[string]string{root: filepath.FromSlash("/outside")}
		f.fs.dirs[filepath.FromSlash("/outside")] = nil
		job := q.pop()
		if job.key() != f.key() || job.directory != (f.game == "palworld") {
			t.Fatalf("expected queued save %v, got %+v", f.key(), job)
		}
		f.d.processFile(t.Context(), job)
		if f.fs.readFileCount != 0 {
			t.Fatal("payload opened through redirected root")
		}
	})
}

func TestMonitorRetryAfterRootRejection(t *testing.T) {
	f := newSyncFixture("palworld")
	f.d.allowedSaveRoots = []string{filepath.FromSlash("/saves")}
	f.d.scanGame(t.Context(), f.game, f.d.cfg.Games[f.game], false)
	f.fs.symlinks = map[string]string{f.path: filepath.FromSlash("/outside")}
	f.fs.dirs[filepath.FromSlash("/outside")] = nil
	n := f.fs.readFileCount
	if n == 0 || f.d.pending[f.key()] == nil {
		t.Fatal("missing initial read or retry candidate")
	}
	f.d.reconcile(t.Context())
	f.tick(t, time.Minute)
	f.tick(t, time.Minute)
	if f.fs.readFileCount != n || f.d.Status().Games[f.game].Watching {
		t.Fatal("retry read rejected root")
	}
}

func TestMonitorOversize(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		f.event(t)
		f.persist(t, 0, true)
		confirmed := f.d.lastPushedSectionHashes[f.key()]
		reads := f.fs.readFileCount
		f.fs.sizes = map[string]int64{f.member: 2 << 30}
		f.d.scanGame(t.Context(), f.game, f.d.cfg.Games[f.game], false)
		f.event(t)
		for range maxRetries + 2 {
			f.tick(t, time.Minute)
			f.d.reconcile(t.Context())
		}
		if confirmed == nil || f.d.lastPushedSectionHashes[f.key()] != confirmed {
			t.Error("size rejection lost the last confirmed save")
		}
		failure := f.ws.sentProto("parseFailed", 0).GetParseFailed()
		limit := "512 MiB"
		if f.game == "palworld" {
			limit = "64 MiB"
		}
		if failure.GetErrorType() != pb.ParseErrorType_PARSE_ERROR_TYPE_RESOURCE_LIMIT ||
			!strings.Contains(failure.GetMessage(), limit) || failure.GetMessage() != f.d.Status().Delivery.Problem {
			t.Errorf("inconsistent size diagnosis: %v, %+v", failure, f.d.Status().Delivery)
		}
		if f.fs.readFileCount != reads || countEventType(f.ws, "parseFailed") != 1 ||
			f.d.Status().Delivery.Failed != 1 {
			t.Fatalf(
				"reads %d, events %v, status %+v",
				f.fs.readFileCount,
				f.ws.sentEventTypes(),
				f.d.Status().Delivery,
			)
		}
		f.fs.sizes = nil
		f.edit("B")
		f.d.reconcile(t.Context())
		f.persist(t, 1, true)
		f.checkSettled(t, "B")
	})
}

type swappingWorld struct {
	*osfs.OSFS
	swap func()
}

func (s *swappingWorld) ReadSave(ctx context.Context, path string, dst []byte, allowed func(string) bool) error {
	if err := s.OSFS.ReadSave(ctx, path, dst, allowed); err != nil {
		return err
	}
	if s.swap != nil {
		s.swap()
		s.swap = nil
	}
	return nil
}

func TestMonitorMixedWorld(t *testing.T) {
	dir := t.TempDir()
	names := []string{"Level.sav", "LevelMeta.sav"}
	write := func(value string) {
		for _, name := range names {
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path+".tmp", []byte(value), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path+".tmp", time.Unix(1700000000, 0), time.Unix(1700000000, 0)); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+".tmp", path); err != nil {
				t.Fatal(err)
			}
		}
	}
	write("A")
	f := newSyncFixture("palworld")
	f.d.allowedSaveRoots = []string{dir}
	f.d.fs = &swappingWorld{osfs.New(), func() { write("B") }}
	f.d.dispatchDirectoryUnit(t.Context(), fileJob{game: f.game, path: dir}, names)
	if len(f.runner.calls) != 0 || countEventType(f.ws, "pushSave") != 0 {
		t.Fatal("mixed revision parsed or pushed")
	}
	f.d.dispatchDirectoryUnit(t.Context(), fileJob{game: f.game, path: dir}, names)
	f.persist(t, 0, true)
	_, entries := readTarEntries(t, f.runner.calls[0].SaveBytes)
	for _, name := range names {
		if entries[name] != "B" {
			t.Fatalf("stale member %q", name)
		}
	}
}

type pausedInventory struct {
	*fakeFS
	started, release chan struct{}
}

func (f *pausedInventory) ReadDir(name string) ([]fs.DirEntry, error) {
	if name == filepath.FromSlash("/saves/d2r") {
		select {
		case <-f.started:
		default:
			close(f.started)
		}
		<-f.release
	}
	return f.fakeFS.ReadDir(name)
}

func TestMonitorSlowSweep(t *testing.T) {
	for _, action := range []string{"stop", "resume", "unenroll"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSyncFixture("d2r")
				d := f.d
				d.scanGame(t.Context(), f.game, d.cfg.Games[f.game], false)
				tree := &pausedInventory{f.fs, make(chan struct{}), make(chan struct{})}
				d.fs = tree
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				defer func() {
					select {
					case <-tree.release:
					default:
						close(tree.release)
					}
				}()
				done := make(chan error, 1)
				go func() { done <- d.eventLoop(ctx) }()
				<-tree.started
				cmd, err := proto.Marshal(
					&pb.Message{Payload: &pb.Message_RescanGame{RescanGame: &pb.RescanGame{GameId: f.game}}},
				)
				if err != nil {
					t.Fatal(err)
				}
				for range 3 {
					f.ws.receive(cmd)
				}
				f.ws.receive(ackBytes(t, f.push(t, 0)))
				time.Sleep(heartbeatInterval)
				synctest.Wait()
				if d.lastPushedSectionHashes[f.key()] == nil || countEventType(f.ws, "sourceHeartbeat") == 0 {
					t.Errorf("sweep blocked ACK or heartbeat: %v", f.ws.sentEventTypes())
				}
				switch action {
				case "unenroll":
					remove, err := proto.Marshal(
						&pb.Message{Payload: &pb.Message_ConfigUpdate{ConfigUpdate: &pb.ConfigUpdate{}}},
					)
					if err != nil {
						t.Fatal(err)
					}
					f.ws.receive(remove)
					synctest.Wait()
					if len(d.watchedDirs) != 0 || len(d.monitoring) != 0 || countEventType(f.ws, "configResult") != 1 {
						t.Fatal("unenrollment waited for inventory")
					}
					close(tree.release)
					synctest.Wait()
					w, ok := d.watcher.(*fakeWatcher)
					if !ok || !slices.Equal(w.removed, []string{filepath.Dir(f.member)}) ||
						len(d.watchedDirs)+len(d.monitoring) != 0 ||
						countEventType(f.ws, "scanCompleted") != 1 {
						t.Fatal("retired inventory restored watch or rescan")
					}
				case "resume":
					f.edit("B")
					close(tree.release)
					synctest.Wait()
					if countEventType(f.ws, "scanCompleted") != 2 || countEventType(f.ws, "pushSave") != 2 {
						t.Fatalf("expected one follow-up rescan and edit: %v", f.ws.sentEventTypes())
					}
					f.persist(t, 1, true)
					if got := f.stored["overview"].GetData().GetFields()["value"].GetStringValue(); got != "B" {
						t.Fatalf("expected latest edit, got %q", got)
					}
				}
				cancel()
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Error("slow enumeration blocked shutdown")
				}
			})
		})
	}
}

func TestMonitorLinkDuringFirstInventory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("d2r")
		d := f.d
		clear(d.watchedDirs)
		tree := &pausedInventory{f.fs, make(chan struct{}), make(chan struct{})}
		d.fs = tree
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() { _ = d.eventLoop(ctx) }()
		f.ws.signalConnected()
		<-tree.started
		// Force the walk to finish in the gap between handleSourceLinked
		// retiring the old generation and requesting its replacement.
		d.mu.Lock()
		d.resetSession()
		d.mu.Unlock()
		close(tree.release)
		synctest.Wait()
		d.rescanSession(ctx)
		synctest.Wait()
		if !d.Status().Games[f.game].Watching || countEventType(f.ws, "pushSave") != 1 {
			t.Fatalf("first inventory lost or duplicated: %v", f.ws.sentEventTypes())
		}
		f.persist(t, 0, true)
	})
}

func TestMonitorLostRemovalKeepsLiveDelivery(t *testing.T) {
	f := newSyncFixture("d2r")
	d := f.d
	d.scanGame(t.Context(), f.game, d.cfg.Games[f.game], false)
	f.fs.dirs[filepath.Dir(f.path)] = nil
	d.reconcile(t.Context())
	if d.Status().Delivery.Pending != 1 {
		t.Fatal("inventory retired an outstanding receipt")
	}
	d.handlePushSaveResult(t.Context(), &pb.PushSaveResult{
		GameId: f.game, PushId: f.push(t, 0).PushId, Error: pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE,
	})
	d.reconcile(t.Context())
	if d.Status().Delivery.Retrying != 1 {
		t.Fatal("inventory retired a scheduled retry")
	}
}

func TestMonitorVanishedWorldRetiresRetry(t *testing.T) {
	f := newSyncFixture("palworld")
	f.event(t)
	p := f.push(t, 0)
	f.d.handlePushSaveResult(t.Context(), &pb.PushSaveResult{
		GameId: f.game, PushId: p.PushId, Error: pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE,
	})
	delete(f.fs.dirs, f.path)
	f.tick(t, time.Minute)
	if len(f.d.pending) != 0 || len(f.d.owners) != 0 || countEventType(f.ws, "parseFailed") != 0 {
		t.Fatal("removed world kept a retry or reported a read error")
	}
}

func TestMonitorTransientEnumeration(t *testing.T) {
	f := newSyncFixture("palworld")
	tree := &flakyTree{fakeFS: f.fs, denied: filepath.Join(f.path, "Players")}
	f.d.fs = tree
	f.d.scanGame(t.Context(), f.game, f.d.cfg.Games[f.game], false)
	f.persist(t, 0, true)
	f.edit("B")
	tree.calls = 0
	tree.err = fs.ErrNotExist
	f.event(t)
	if tree.calls == 0 || len(f.runner.calls) != 1 || countEventType(f.ws, "pushSave") != 1 ||
		countEventType(f.ws, "parseFailed") != 0 || f.d.Status().Delivery.Retrying != 1 {
		t.Fatalf(
			"transient enumeration: calls %d, events %v, delivery %+v",
			tree.calls,
			f.ws.sentEventTypes(),
			f.d.Status().Delivery,
		)
	}
	tree.err = nil
	f.d.reconcile(t.Context())
	f.tick(t, time.Minute)
	f.persist(t, 1, true)
	f.checkSettled(t, "B")
}

// Both enrollments accept this exact path. A single filesystem event must
// produce independently confirmable snapshots, even when both jobs queue.
func TestSharedFileDelivery(t *testing.T) {
	f := newSyncFixture("d2r")
	d := f.d
	d.allowedSaveRoots = testAllSaveRoots()
	cfg := d.cfg.Games[f.game]
	d.storeGameCfg("other", cfg)
	f.runner.results["other"] = newD2RState()
	f.runner.results["other"].Identity.GameID = "other"
	d.scanGame(t.Context(), f.game, cfg, false)
	d.scanGame(t.Context(), "other", cfg, false)
	if !d.Status().Games["other"].Watching || !d.Status().Games[f.game].Watching {
		t.Fatal("both watches required")
	}
	if n := countEventType(f.ws, "pushSave"); n != 2 || d.Status().Delivery.Pending != 2 {
		t.Fatalf("initial pushes = %d, delivery = %+v, want two outstanding snapshots", n, d.Status().Delivery)
	}
	ackPush(t, d, f.ws, 0)
	ackPush(t, d, f.ws, 1)
	if d.Status().Delivery != (DeliveryStatus{}) {
		t.Fatal("initial uploads did not settle")
	}
	q := &fileQueue{jobs: make(map[gamePath]fileJob)}
	d.work = q
	f.edit("B")
	f.runner.results["other"].Summary = "edited"
	f.event(t)
	for q.order.Len() > 0 {
		d.processFile(t.Context(), q.pop())
	}
	if got := countEventType(f.ws, "pushSave"); got != 4 {
		t.Fatalf("expected two initial and two edited snapshots, got %d", got)
	}
	if f.push(t, 2).GameId == f.push(t, 3).GameId {
		t.Fatal("both edited snapshots targeted the same game")
	}
	for i, want := range []int{2, 2, 1, 0} {
		ackPush(t, d, f.ws, i)
		if got := d.Status().Delivery.Pending; got != want {
			t.Fatalf("after receipt %d, pending = %d, want %d", i, got, want)
		}
	}
}

func TestMonitorRescanSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("d2r")
		d := f.d
		socket := &rotatingConnection{f.ws, 1}
		d.ws = socket
		cfg := d.cfg.Games[f.game]
		d.scanGame(t.Context(), f.game, cfg, false)
		tree := &pausedInventory{f.fs, make(chan struct{}), make(chan struct{})}
		d.fs = tree
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		d.startSweeps(ctx)
		<-tree.started
		d.requestScan(ctx, f.game, scanRequest{cfg: cfg, reset: true, session: socket.Session()})
		socket.generation++
		close(tree.release)
		synctest.Wait()
		if d.attempts[f.push(t, 0).GetPushId()] == nil || countEventType(f.ws, "scanStarted") != 1 {
			t.Fatal("retired rescan reset delivery or started another inventory")
		}
		d.requestScan(ctx, f.game, scanRequest{cfg: cfg, reset: true, session: socket.Session()})
		synctest.Wait()
		f.persist(t, 1, true)
	})
}

type growingWorld struct {
	*fakeFS
	beforeStamp func()
}

func (w *growingWorld) Stat(path string) (fs.FileInfo, error) {
	if w.beforeStamp != nil {
		w.beforeStamp()
		w.beforeStamp = nil
	}
	return w.fakeFS.Stat(path)
}

func TestDirectoryMembershipDuringRead(t *testing.T) {
	f := newSyncFixture("palworld")
	players := filepath.Join(f.path, "Players")
	f.fs.dirs[players] = nil
	f.d.fs = &growingWorld{f.fs, func() {
		// The first enumeration has finished. B never existed without player2.
		f.fs.dirs[players] = []string{"player2.sav"}
		f.fs.files[filepath.Join(players, "player2.sav")] = []byte("new")
		f.edit("B")
	}}
	f.event(t)
	if len(f.runner.calls) != 0 || countEventType(f.ws, "pushSave") != 0 || f.d.Status().Delivery.Retrying != 1 {
		t.Fatal("accepted a world with stale membership")
	}
	f.tick(t, time.Second)
	f.persist(t, 0, true)
	_, entries := readTarEntries(t, f.runner.calls[0].SaveBytes)
	if entries["Level.sav"] != "B" || entries["Players/player2.sav"] != "new" {
		t.Fatalf("missing revision on retry: %v", entries)
	}
}

func TestDirectoryMissingInitialStamp(t *testing.T) {
	f := newSyncFixture("palworld")
	f.d.fs = &transientStat{timedSlots: timedSlots{fakeFS: f.fs}, fail: f.member}
	f.event(t)
	if f.fs.readFileCount != 0 || len(f.runner.calls) != 0 || f.d.Status().Delivery.Retrying != 1 {
		t.Fatal("read a directory without a complete set of initial stamps")
	}
	f.edit("B")
	f.tick(t, time.Second)
	f.persist(t, 0, true)
	f.checkSettled(t, "B")
}
