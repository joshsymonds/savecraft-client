package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

func nativeMonitorFixture(cfg Config, files *fakeFS) {
	for id, game := range cfg.Games {
		game.SavePath = filepath.FromSlash(game.SavePath)
		cfg.Games[id] = game
	}
	nativeFixturePaths(files.dirs)
	nativeFixturePaths(files.files)
}

type failingWatcher struct {
	*fakeWatcher
	fail map[string]bool
}

func (w *failingWatcher) Add(dir string) error {
	if w.fail[dir] {
		return errors.New("no descriptors")
	}
	return w.fakeWatcher.Add(dir)
}
func (w *failingWatcher) AddDirectoryUnit(dir string, exclude []string) error {
	if w.fail[dir] {
		return errors.New("no descriptors")
	}
	return w.fakeWatcher.AddDirectoryUnit(dir, exclude)
}
func TestMonitorFailedRegistration(t *testing.T) {
	for _, directory := range []bool{false, true} {
		cfg, files, pm, id, root := d2rConfig(), d2rFS(), &fakePluginManager{}, "d2r", "/saves/d2r"
		if directory {
			cfg, files, pm, id, root = palworldConfig(), palworldFS(), palworldPluginManager(), "palworld", palworldSaveDir
		}
		nativeMonitorFixture(cfg, files)
		w := &failingWatcher{newFakeWatcher(), map[string]bool{filepath.FromSlash(root): true}}
		ws := newFakeWSClient()
		d := New(
			cfg,
			files,
			w,
			&fakeRunner{results: map[string]*GameState{id: newFixtureState(id)}},
			ws,
			pm,
			nil,
			testLogger(),
		)
		d.allowedSaveRoots = []string{filepath.FromSlash("/saves")}
		d.scanGame(t.Context(), id, cfg.Games[id], false)
		if d.Status().Games[id].Watching || countEventType(ws, "watching") != 0 {
			t.Errorf("%s reported watching with zero successful registrations", id)
		}
		if countEventType(ws, "configResult") == 0 {
			t.Errorf("%s registration error invisible", id)
		}
		if countEventType(ws, "pushSave") != 1 {
			t.Errorf("%s lost initial save despite readable files", id)
		}
	}
}

func TestMonitorEmptyThenFirstSave(t *testing.T) {
	files := d2rFS()
	files.dirs["/saves/d2r"] = nil
	cfg := d2rConfig()
	nativeMonitorFixture(cfg, files)
	ws := newFakeWSClient()
	d := New(cfg, files, newFakeWatcher(), d2rRunner(), ws, &fakePluginManager{}, nil, testLogger())
	d.scanGame(t.Context(), "d2r", cfg.Games["d2r"], false)
	if !d.Status().Games["d2r"].Watching || countEventType(ws, "watching") != 1 ||
		countEventType(ws, "gameNotFound") != 0 {
		t.Errorf("empty existing path events %v", ws.sentEventTypes())
	}
	for path := range files.files {
		d.handleFileEvent(t.Context(), FileEvent{Path: path, Op: FileCreate})
	}
	if countEventType(ws, "pushSave") != 1 {
		t.Errorf("missed first save")
	}
}
func TestMonitorGlobGrowth(t *testing.T) {
	f := newSyncFixture("palworld")
	d, files, ws := f.d, f.fs, f.ws
	w := &failingWatcher{newFakeWatcher(), map[string]bool{}}
	d.watcher = w
	clear(d.watchedDirs)
	d.scanGame(t.Context(), f.game, d.cfg.Games[f.game], false)
	if g := d.Status().Games[f.game]; g.SaveCount != 1 || g.WatchError != "" {
		t.Fatalf("initial watch: %+v", g)
	}

	parent := filepath.Dir(f.path)
	added := filepath.Join(parent, "SAVEID2")
	files.dirs[parent] = append(files.dirs[parent], "SAVEID2")
	files.dirs[added] = []string{"Level.sav"}
	files.files[filepath.Join(added, "Level.sav")] = []byte("world2")
	w.fail[added] = true
	d.reconcile(t.Context())
	g, result := d.Status().Games[f.game], configResultGame(t, ws, f.game)
	if !g.Watching || g.SaveCount != 1 || !strings.Contains(g.WatchError, "partial") ||
		result.Success || result.Error != g.WatchError {
		t.Fatalf("partial coverage: status %+v, result %v", g, result)
	}

	ws.sent = nil
	delete(w.fail, added)
	d.reconcile(t.Context())
	g, result = d.Status().Games[f.game], configResultGame(t, ws, f.game)
	if !g.Watching || g.SaveCount != 2 || g.WatchError != "" || !result.Success || result.Error != "" {
		t.Fatalf("recovered coverage: status %+v, result %v", g, result)
	}
}

func TestMonitorRecovery(t *testing.T) {
	f := newSyncFixture("d2r")
	d, ws, files := f.d, f.ws, f.fs
	cfg := d.cfg
	root := filepath.Dir(f.member)
	w := &failingWatcher{newFakeWatcher(), map[string]bool{root: true}}
	d.watcher = w
	clear(d.watchedDirs)
	d.scanGame(t.Context(), "d2r", cfg.Games["d2r"], false)
	if d.Status().Games["d2r"].WatchError == "" || configResultGame(t, ws, "d2r").Success {
		t.Fatal("no registration error")
	}
	delete(w.fail, root)
	d.reconcile(t.Context())
	if g := d.Status().Games["d2r"]; !g.Watching || g.WatchError != "" {
		t.Fatal(g)
	}
	f.persist(t, 0, true)
	f.edit("B")
	d.watchFailure(t.Context(), errors.New("overflow"))
	if d.Status().Games["d2r"].WatchError == "" {
		t.Fatal("lost overflow")
	}
	d.reconcile(t.Context())
	f.persist(t, 1, false)
	if f.d.Status().Delivery.Pending != 1 {
		t.Fatal("overflow edit not pending")
	}
	delete(files.dirs, root)
	d.handleFileEvent(t.Context(), FileEvent{Op: FileRemove, Path: root})
	if d.Status().Games["d2r"].Watching {
		t.Fatal("stale watch survived removal")
	}
	if d.Status().Delivery.Pending != 0 {
		t.Fatal("removed root retained its pending child upload")
	}
	files.dirs[root] = []string{"Hammerdin.d2s"}
	f.edit("C")
	d.reconcile(t.Context())
	if !d.Status().Games["d2r"].Watching {
		t.Fatal("missed replacement")
	}
	ackPush(t, d, ws, 1)
	if d.Status().Delivery.Pending != 1 {
		t.Fatal("retired child receipt settled replacement")
	}
	f.persist(t, 2, true)
	f.checkSettled(t, "C")
}

func TestMonitorLockedRead(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			f.fs.readErrs = map[string]error{f.member: os.ErrPermission}
			f.d.scanGame(t.Context(), f.game, f.d.cfg.Games[f.game], false)
			if f.fs.readFileCount < 1 || f.fs.readFileCount > 3 || countEventType(f.ws, "parseFailed") != 1 ||
				len(f.runner.calls) != 0 {
				t.Fatalf("reads %d events %v", f.fs.readFileCount, f.ws.sentEventTypes())
			}
			f.fs.readErrs = nil
			f.tick(t, time.Minute)
			f.persist(t, 0, true)
			if f.game != "palworld" {
				delete(f.fs.files, f.path)
				f.event(t)
				if countEventType(f.ws, "parseFailed") != 1 {
					t.Fatal("rotation alarm")
				}
			}
		})
	})
}

func TestMonitorControlDuringParse(t *testing.T) {
	cfg, files, ws := d2rConfig(), d2rFS(), newFakeWSClient()
	nativeMonitorFixture(cfg, files)
	runner := &blockingRunner{started: make(chan struct{}), release: make(chan struct{}), state: newD2RState()}
	d := New(cfg, files, newFakeWatcher(), runner, ws, nil, nil, testLogger())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	defer func() { close(runner.release); cancel(); <-done }()
	select {
	case <-runner.started:
	case <-time.After(3 * time.Second):
		t.Fatal("parse not started")
	}
	if got := d.Status().Delivery; got.Pending != 1 {
		t.Errorf("while parsing: %+v", got)
	}
	data, err := proto.Marshal(
		&pb.Message{Payload: &pb.Message_TestPath{TestPath: &pb.TestPath{GameId: "d2r", Path: "/nonexistent"}}},
	)
	if err != nil {
		t.Fatal(err)
	}
	ws.receive(data)
	waitFor(t, func() bool { return countEventType(ws, "testPathResult") == 1 })
}

func TestMonitorCoalesceAndOverflow(t *testing.T) {
	cfg, files, ws := d2rConfig(), d2rFS(), newFakeWSClient()
	nativeMonitorFixture(cfg, files)
	d := New(cfg, files, newFakeWatcher(), d2rRunner(), ws, nil, nil, testLogger())
	q := &fileQueue{jobs: make(map[gamePath]fileJob)}
	d.work = q
	d.scanGame(t.Context(), "d2r", cfg.Games["d2r"], false)
	root := cfg.Games["d2r"].SavePath
	for range 1000 {
		d.handleFileEvent(t.Context(), FileEvent{Path: filepath.Join(root, "Hammerdin.d2s")})
	}
	if len(q.jobs) != 1 {
		t.Fatal("duplicate work")
	}
	for i := range maxUnscanned + 1 {
		d.handleFileEvent(t.Context(), FileEvent{Path: filepath.Join(root, fmt.Sprintf("%d.d2s", i))})
	}
	if !q.overflow || len(q.jobs) != maxUnscanned+1 || files.readFileCount != 0 {
		t.Fatal("unbounded intake")
	}
	latest := filepath.Join(root, "latest.d2s")
	files.dirs[root] = []string{"latest.d2s"}
	files.files[latest] = []byte("latest")
	d.reconcile(t.Context())
	if len(q.jobs) != 1 || q.jobs[gamePath{"d2r", latest}].game != "d2r" {
		t.Fatal("lost latest eligible path")
	}
}

func TestMonitorDeniedGlobParent(t *testing.T) {
	cfg, files, ws := palworldConfig(), palworldFS(), newFakeWSClient()
	nativeMonitorFixture(cfg, files)
	tree := &flakyTree{fakeFS: files, denied: filepath.FromSlash("/saves/palworld/SaveGames"), err: os.ErrPermission}
	d := New(
		cfg,
		tree,
		newFakeWatcher(),
		&fakeRunner{},
		ws,
		palworldPluginManager(),
		nil,
		testLogger(),
	)
	d.allowedSaveRoots = []string{filepath.FromSlash("/saves")}
	d.scanGame(t.Context(), "palworld", cfg.Games["palworld"], false)
	if tree.calls == 0 || d.Status().Games["palworld"].WatchError == "" || countEventType(ws, "gameNotFound") != 0 {
		t.Fatalf("denial mistaken for missing path: %v", ws.sentEventTypes())
	}
}

func TestMonitorAdmissionAndDisable(t *testing.T) {
	cfg, files, ws := d2rConfig(), d2rFS(), newFakeWSClient()
	nativeMonitorFixture(cfg, files)
	game := cfg.Games["d2r"]
	game.FilePatterns = []string{"Hero*"}
	game.ExcludeSaves = []string{"hero2.d2s"}
	cfg.Games["d2r"] = game
	d := New(cfg, files, newFakeWatcher(), d2rRunner(), ws, nil, nil, testLogger())
	d.scanGame(t.Context(), "d2r", game, false)
	q := &fileQueue{jobs: map[gamePath]fileJob{}}
	d.work = q
	for _, name := range []string{"Hero1.tmp", "Hero2.d2s", "NPC.d2s"} {
		path := filepath.Join(game.SavePath, name)
		files.files[path] = []byte("excluded")
		d.handleFileEvent(t.Context(), FileEvent{Path: path})
		if len(q.jobs) != 0 {
			t.Fatalf("queued excluded %s", name)
		}
		// Check the worker's independent guard with an already queued name.
		d.processFile(t.Context(), fileJob{game: "d2r", path: path, generation: d.pluginGenerations["d2r"]})
		if files.readFileCount != 0 {
			t.Fatalf("read excluded %s", name)
		}
	}
	hero := filepath.Join(game.SavePath, "Hero1.d2s")
	files.files[hero] = []byte("accepted")
	d.handleFileEvent(t.Context(), FileEvent{Path: hero})
	d.processFile(t.Context(), q.pop())
	if files.readFileCount != 1 {
		t.Fatal("eligible control was not read")
	}
	files.readFileCount = 0
	game.Enabled = false
	d.storeGameCfg("d2r", game)
	d.handleFileEvent(t.Context(), FileEvent{Path: hero})
	if len(q.jobs) != 0 || files.readFileCount != 0 {
		t.Fatal("admitted save after disable")
	}
}

func TestMonitorFirstWorldAfterEmptyGlob(t *testing.T) {
	cfg, files, ws := palworldConfig(), palworldFS(), newFakeWSClient()
	nativeMonitorFixture(cfg, files)
	world := filepath.FromSlash(palworldSaveDir)
	parent := filepath.Dir(world)
	delete(files.dirs, world)
	files.dirs[parent] = nil
	runner := &fakeRunner{results: map[string]*GameState{"palworld": newFixtureState("palworld")}}
	d := New(cfg, files, newFakeWatcher(), runner, ws, palworldPluginManager(), nil, testLogger())
	d.allowedSaveRoots = []string{filepath.FromSlash("/saves")}
	d.scanGame(t.Context(), "palworld", cfg.Games["palworld"], false)
	if countEventType(ws, "watching") != 0 {
		t.Fatal("empty glob registered")
	}
	files.dirs[parent] = []string{"SAVEID1"}
	files.dirs[world] = nil
	d.reconcile(t.Context())
	if g := d.Status().Games["palworld"]; !g.Watching || g.FilesMonitored != 0 || len(runner.calls) != 0 {
		t.Fatal(g)
	}
	files.dirs[world] = []string{"Level.sav"}
	d.reconcile(t.Context())
	if countEventType(ws, "pushSave") != 1 || d.Status().Games["palworld"].FilesMonitored != 1 {
		t.Fatal("missed first world without notification")
	}
}

func TestMonitorMemberGlob(t *testing.T) {
	f := newSyncFixture("palworld")
	f.fs.dirs[f.path] = []string{"Players1"}
	players := filepath.Join(f.path, "Players1")
	f.fs.dirs[players] = []string{"hero.sav"}
	f.fs.files[filepath.Join(players, "hero.sav")] = []byte("hero")
	for _, pattern := range []string{"Players[^/]*/*.sav", "Players1[/]*.sav", `Players1\/*.sav`} {
		members := []string{pattern}
		got, err := f.d.listMembers(t.Context(), f.path, members, nil)
		if err != nil || len(got) != 1 || got[0] != "Players1/hero.sav" || memberSubtree("Logs", members) {
			t.Errorf("glob %q: got %v, %v", pattern, got, err)
		}
	}
}
