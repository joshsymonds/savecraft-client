package daemon

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/osfs"
	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
)

type coarseFS struct{ *fakeFS }
type coarseFile struct{ stampedFile }

func (coarseFile) ModTime() time.Time { return time.Unix(1700000000, 0) }
func (c coarseFS) Stat(name string) (fs.FileInfo, error) {
	info, err := c.fakeFS.Stat(name)
	if err != nil || info.IsDir() {
		return info, err
	}
	return coarseFile{stampedFile{info, 1700000000000000000}}, nil
}

func TestMonitorMissedSameTickEdit(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		f.d.fs = coarseFS{f.fs}
		f.d.scanGame(t.Context(), f.game, f.d.cfg.Games[f.game], false)
		f.persist(t, 0, true)
		f.edit("B")
		f.d.reconcile(t.Context())
		f.persist(t, 1, true)
		f.checkSettled(t, "B")
	})
}

func TestMonitorLinkedGlob(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "linked")
	parent := filepath.Join(base, "SaveGames", "account")
	for _, dir := range []string{parent, target} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(parent, "SAVEID1")
	if err := os.Symlink(target, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "Level.sav"), []byte("linked level"), 0600); err != nil {
		t.Fatal(err)
	}
	f := newSyncFixture("palworld")
	f.d.fs = osfs.New()
	f.d.allowedSaveRoots = []string{base}
	cfg := f.d.cfg.Games[f.game]
	cfg.SavePath = filepath.Join(base, "SaveGames", "*", "*")
	f.d.storeGameCfg(f.game, cfg)
	f.d.scanGame(t.Context(), f.game, cfg, false)
	if p := f.persist(t, 0, true); p.FileName != "SAVEID1" {
		t.Fatalf("unexpected save name %q", p.FileName)
	}
	_, entries := readTarEntries(t, f.runner.calls[0].SaveBytes)
	if entries["Level.sav"] != "linked level" {
		t.Fatalf("unexpected archive %v", entries)
	}
}

// CheckNativeWatch drives the real watcher without a sweep worker so polling
// cannot mask missing native notifications.
func CheckNativeWatch(t *testing.T, w Watcher, order []string) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "saves")
	for _, dir := range []string{"Alpha", "Beta", "Players1"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{Games: map[string]GameConfig{}}
	pm := &fakePluginManager{manifests: map[string]pluginmgr.PluginInfo{
		"a": {
			Unit:        unitDirectory,
			Members:     []string{"Alpha/*.sav", "level.dat", "Players[^/]*/*.sav"},
			ExcludeDirs: []string{"Beta"},
		},
		"b": {
			Unit:        unitDirectory,
			Members:     []string{"*/*.sav", "small.dat"},
			ExcludeDirs: []string{"alpha", "Players1", "Players2"},
		},
	}}
	d := New(cfg, osfs.New(), w, &fakeRunner{}, newFakeWSClient(), pm, nil, testLogger())
	d.allowedSaveRoots = []string{root}
	q := &fileQueue{jobs: map[gamePath]fileJob{}}
	d.work = q
	for _, id := range order {
		game := GameConfig{SavePath: root, Enabled: true, FileExtensions: []string{".d2s"}}
		d.storeGameCfg(id, game)
		d.scanGame(t.Context(), id, game, false)
		if !d.Status().Games[id].Watching {
			t.Fatalf("missing owner %s", id)
		}
	}
	write := func(name, id string) {
		t.Helper()
		path := filepath.Join(root, name)
		// Publish one native move into the watched tree. Separate Create
		// and Write events can legitimately span two debounce windows.
		staged := filepath.Join(base, "staged")
		if err := os.WriteFile(staged, []byte("save"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(staged, path); err != nil {
			t.Fatal(err)
		}
		select {
		case ev := <-w.Events():
			d.handleFileEvent(t.Context(), ev)
			want := root
			if id == "file" {
				want = path
			}
			job := q.pop()
			if job.key() != (gamePath{id, want}) || len(q.jobs) != 0 || ev.Data != nil {
				t.Fatalf("%s: got %v and %d extra jobs from %v", name, job.key(), len(q.jobs), ev)
			}
		case <-time.After(time.Second):
			t.Fatalf("missed native edit to %s", name)
		}
	}
	if slices.Contains(order, "file") {
		write("Hero.d2s", "file")
		write("level.dat", "a")
		if order[0] == "a" {
			d.unwatchGame(t.Context(), "a")
			d.reconcile(t.Context())
			for q.order.Len() != 0 {
				q.pop()
			}
			write("Next.d2s", "file")
		}
		return
	}
	write("small.dat", "b")
	write("level.dat", "a")
	write("Alpha/a.sav", "a")
	write("Beta/b.sav", "b")
	write("Players1/hero.sav", "a")
	if err := os.Mkdir(filepath.Join(root, "Players2"), 0700); err != nil {
		t.Fatal(err)
	}
	write("Players2/hero.sav", "a")
}

// A quiet inventory can skip an unchanged confirmed world only with
// trustworthy metadata. Exercise that fast path after a locked read.
func TestMonitorUnrelatedEditAfterRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("palworld")
		f.d.fs = &stampedFS{fakeFS: f.fs}
		f.fs.readErrs = map[string]error{f.member: os.ErrPermission}
		f.d.scanGame(t.Context(), f.game, f.d.cfg.Games[f.game], false)
		f.fs.readErrs = nil
		f.tick(t, time.Minute)
		f.persist(t, 0, true)
		reads := f.fs.readFileCount
		f.fs.dirs[f.path] = append(f.fs.dirs[f.path], "unrelated.tmp")
		f.d.reconcile(t.Context())
		if reads != f.fs.readFileCount {
			t.Fatal("read world for unrelated edit")
		}
	})
}

// Give native event tests reliable stamps even on coarse test volumes.
type countedWorld struct {
	*osfs.OSFS
	reads int
}

func (c *countedWorld) Stat(path string) (fs.FileInfo, error) {
	info, err := c.OSFS.Stat(path)
	if err != nil || info.IsDir() {
		return info, err
	}
	return stampedFile{info, 1700000000123456789}, nil
}

func (c *countedWorld) ReadSave(ctx context.Context, path string, dst []byte, allowed func(string) bool) error {
	c.reads++
	return c.OSFS.ReadSave(ctx, path, dst, allowed)
}

// CheckSubtreeRemoval verifies both sides of a directory rename. Moving
// an empty directory is harmless, but a moved member must leave the archive.
func CheckSubtreeRemoval(t *testing.T, w Watcher) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "world")
	players := filepath.Join(root, "Players")
	if err := os.MkdirAll(players, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Level.sav"), []byte("level"), 0600); err != nil {
		t.Fatal(err)
	}
	f := newSyncFixture("palworld")
	d := f.d
	files := &countedWorld{OSFS: osfs.New()}
	d.fs = files
	d.allowedSaveRoots = []string{base}
	d.watcher = w
	clear(d.watchedDirs)
	cfg := d.cfg.Games[f.game]
	cfg.SavePath = root
	d.storeGameCfg(f.game, cfg)
	d.scanGame(t.Context(), f.game, cfg, false)
	f.persist(t, 0, true)
	consume := func() {
		t.Helper()
		select {
		case ev := <-w.Events():
			d.handleFileEvent(t.Context(), ev)
		case <-time.After(time.Second):
			t.Fatal("missing directory change")
		}
	}
	if err := os.Remove(players); err != nil {
		t.Fatal(err)
	}
	consume()
	if files.reads != 1 {
		t.Fatalf("empty subtree removal caused %d extra reads", files.reads-1)
	}
	if err := os.Mkdir(players, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(players, "hero.sav"), []byte("hero"), 0600); err != nil {
		t.Fatal(err)
	}
	consume()
	f.persist(t, 1, true)
	if err := os.Rename(players, filepath.Join(base, "moved")); err != nil {
		t.Fatal(err)
	}
	consume()
	f.persist(t, 2, true)
	_, entries := readTarEntries(t, f.runner.calls[2].SaveBytes)
	if len(entries) != 1 || entries["Level.sav"] != "level" {
		t.Fatalf("unexpected archive %v", entries)
	}
}
