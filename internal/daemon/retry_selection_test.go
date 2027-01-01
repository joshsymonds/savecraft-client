package daemon

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
)

type promotingRunner struct {
	*fakeRunner
	beforeLookup func()
}

func (r *promotingRunner) RunIfCurrent(
	ctx context.Context, game, name string, data []byte, status func(string), current func() bool,
) (*GameState, error) {
	if promote := r.beforeLookup; promote != nil {
		r.beforeLookup = nil
		promote()
	}
	if !current() {
		return nil, errors.New("retired selection")
	}
	r.results[game].Identity.SaveName = name
	return r.Run(ctx, game, name, data, status)
}

func TestDirectorySelectionDuringPromotionRetry(t *testing.T) {
	ctx := t.Context()
	f := newSyncFixture("palworld")
	mgr, cache, reg, publish := signedUpdates(t, f.game)
	runner := &promotingRunner{fakeRunner: f.runner}
	f.d.runner, f.d.plugins = runner, mgr
	selectMember := func(name string) {
		info := reg.manifest[f.game]
		info.Unit, info.Members = unitDirectory, []string{name}
		reg.manifest[f.game] = info
	}
	selectMember("old.sav")
	parent := filepath.Dir(f.path)
	other := filepath.Join(parent, "SAVEID2")
	f.fs.dirs[parent] = append(f.fs.dirs[parent], filepath.Base(other))
	for _, root := range []string{f.path, other} {
		f.fs.dirs[root] = []string{"old.sav", "new.sav"}
		for _, name := range f.fs.dirs[root] {
			f.fs.files[filepath.Join(root, name)] = []byte(name)
		}
	}
	f.d.announceOnline(ctx)
	a, b := f.push(t, 0), f.push(t, 1)
	if a.FileName != filepath.Base(f.path) {
		a, b = b, a
	}
	for _, call := range runner.calls {
		if names, _ := readTarEntries(t, call.SaveBytes); !slices.Equal(names, []string{"old.sav"}) {
			t.Fatalf("v1 received %v for %s", names, call.FileName)
		}
	}
	f.d.handleCommand(ctx, ackBytes(t, b))
	publish("2.0.0")
	selectMember("new.sav")
	denied := pluginmgr.WithBeforePublish(ctx, func(pluginmgr.Activation, *pluginmgr.PluginInfo, func() error) error {
		return fs.ErrPermission
	})
	if _, err := mgr.ActivateAvailable(denied, f.game, "2.0.0"); !errors.Is(err, fs.ErrPermission) ||
		!cache.HasVersion(f.game, "1.0.0") {
		t.Fatalf("expected v1 to survive failed promotion: %v", err)
	}
	txn, updates := f.d.pluginTransaction(ctx)
	starts := countEventType(f.ws, "parseStarted")
	runner.beforeLookup = func() {
		if countEventType(f.ws, "parseStarted") != starts+1 || f.d.attempts[a.GetPushId()] == nil {
			t.Fatal("expected B to start parsing while A awaited a receipt")
		}
		if _, err := mgr.ActivateAvailable(txn, f.game, "2.0.0"); err != nil {
			t.Fatal(err)
		}
		f.d.handleCommand(ctx, ackBytes(t, a))
	}
	f.fs.files[filepath.Join(other, "old.sav")] = []byte("edit")
	f.d.handleFileEvent(ctx, FileEvent{Path: other, Op: FileModify})
	if len(runner.calls) != 2 || !cache.HasVersion(f.game, "2.0.0") {
		t.Fatal("retired archive reached the new parser or promotion did not run")
	}
	f.d.pluginActivated(ctx, updates[f.game], updates)
	if len(runner.calls) != 4 {
		t.Fatal("expected both worlds to be rescanned")
	}
	for _, call := range runner.calls[2:] {
		if names, _ := readTarEntries(t, call.SaveBytes); !slices.Equal(names, []string{"new.sav"}) {
			t.Fatalf("v2 received %v for %s", names, call.FileName)
		}
	}
}
