package daemon

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/signing"
)

// updateFixture serves signed bytes and simulates a transient loader failure.
type updateFixture struct {
	key         ed25519.PrivateKey
	manifest    map[string]pluginmgr.PluginInfo
	files       map[string][]byte
	fail        string
	download    func(string)
	afterCommit func(string)
	loads       int
	loaded      string
}

func (f *updateFixture) FetchManifest(context.Context) (map[string]pluginmgr.PluginInfo, error) {
	body, err := json.Marshal(map[string]map[string]pluginmgr.PluginInfo{"plugins": f.manifest})
	if err != nil {
		return nil, err
	}
	pub, ok := f.key.Public().(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("invalid fixture key")
	}
	return pluginmgr.ParseSignedManifest(pub, body, signing.Sign(f.key, body))
}

func (f *updateFixture) Download(_ context.Context, url string) ([]byte, error) {
	if f.download != nil {
		f.download(url)
	}
	return f.files[url], nil
}

func (f *updateFixture) LoadPluginWithCommit(_ context.Context, id string, wasm, _ []byte, commit func() error) error {
	f.loads++
	if f.fail == id {
		return errors.New("compile failed at /private/path")
	}
	if commit != nil {
		if err := commit(); err != nil {
			return err
		}
		f.loaded = string(wasm)
		if f.afterCommit != nil {
			f.afterCommit(id)
		}
	}
	return nil
}

func signedUpdates(
	tb testing.TB,
	games ...string,
) (*pluginmgr.Manager, *pluginmgr.Cache, *updateFixture, func(string)) {
	tb.Helper()
	pub, priv, err := signing.GenerateKeypair()
	if err != nil {
		tb.Fatal(err)
	}
	f := &updateFixture{key: priv}
	publish := func(version string) {
		f.manifest = map[string]pluginmgr.PluginInfo{}
		f.files = map[string][]byte{}
		for _, game := range games {
			wasm := []byte(game + version)
			f.manifest[game] = pluginmgr.PluginInfo{
				GameID:  game,
				URL:     game,
				Version: version,
				SHA256:  fmt.Sprintf("%x", sha256.Sum256(wasm)),
			}
			f.files[game] = wasm
			f.files[game+".sig"] = signing.Sign(priv, wasm)
		}
	}
	publish("1.0.0")
	cache := pluginmgr.NewCache(tb.TempDir())
	mgr := pluginmgr.NewManager(f, cache, f, pub, testLogger(), pluginmgr.WithDaemonVersion("1"))
	return mgr, cache, f, publish
}

func newUpdateDaemon(t *testing.T) (*Daemon, *fakeWSClient, *pluginmgr.Cache, *updateFixture, func(string)) {
	t.Helper()
	mgr, cache, f, publish := signedUpdates(t, "d2r", "rimworld")
	cfg := Config{Games: map[string]GameConfig{"d2r": {}, "rimworld": {}}}
	ws := newFakeWSClient()
	d := New(cfg, &fakeFS{}, newFakeWatcher(), &fakeRunner{}, ws, mgr, nil, testLogger())
	for id := range cfg.Games {
		if err := mgr.EnsurePlugin(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	return d, ws, cache, f, publish
}

func TestPluginBatchRetry(t *testing.T) {
	d, ws, cache, f, publish := newUpdateDaemon(t)
	publish("2.0.0")
	f.fail = "rimworld"
	updated, err := d.UpdatePlugins(t.Context())
	if err == nil || !strings.Contains(err.Error(), "rimworld") || !slices.Equal(updated, []string{"d2r"}) {
		t.Errorf("partial batch = %v, %v", updated, err)
	}
	if !cache.HasVersion("rimworld", "1.0.0") || d.pluginGenerations["rimworld"] != 0 ||
		d.pluginGenerations["d2r"] != 1 {
		t.Errorf("failed game must retain v1 and generation, generations=%v", d.pluginGenerations)
	}
	failed := ws.sentProto("pluginDownloadFailed", 0).GetPluginDownloadFailed()
	if failed.GetGameId() != "rimworld" || strings.Contains(failed.GetMessage(), "/private") {
		t.Errorf("failure event = %v", failed)
	}
	f.fail = ""
	updated, err = d.UpdatePlugins(t.Context())
	if err != nil || !slices.Equal(updated, []string{"rimworld"}) || !cache.HasVersion("rimworld", "2.0.0") {
		t.Errorf("same-version retry = %v, %v", updated, err)
	}
	d.checkPluginUpdates(t.Context())
	for i, id := range []string{"d2r", "rimworld"} {
		event := ws.sentProto("pluginUpdated", i).GetPluginUpdated()
		if event.GetGameId() != id || event.GetVersion() != "2.0.0" || d.pluginGenerations[id] != 1 {
			t.Errorf("activation %d = %v, generations %v", i, event, d.pluginGenerations)
		}
	}
	if countEventType(ws, "pluginUpdated") != 2 {
		t.Error("expected exactly two activations")
	}
}

func TestPluginNotificationRetry(t *testing.T) {
	d, ws, cache, f, publish := newUpdateDaemon(t)
	publish("2.0.0")
	notice := &pb.PluginAvailable{GameId: "d2r", Version: "2.0.0"}
	f.fail = "d2r"
	d.handlePluginAvailable(t.Context(), notice)
	if !cache.HasVersion("d2r", "1.0.0") || countEventType(ws, "pluginUpdated") != 0 ||
		countEventType(ws, "pluginDownloadFailed") != 1 {
		t.Fatalf("failed notification changed active state: %v", ws.sentEventTypes())
	}
	f.fail = ""
	d.handlePluginAvailable(t.Context(), notice)
	d.handlePluginAvailable(t.Context(), notice)
	if !cache.HasVersion("d2r", "2.0.0") || d.pluginGenerations["d2r"] != 1 ||
		countEventType(ws, "pluginUpdated") != 1 ||
		ws.sentProto("pluginUpdated", 0).GetPluginUpdated().GetVersion() != "2.0.0" {
		t.Fatalf("retry and duplicate: %v, %v", ws.sentEventTypes(), d.pluginGenerations)
	}
}

func TestPluginPeriodicPartialFailure(t *testing.T) {
	d, ws, _, f, publish := newUpdateDaemon(t)
	publish("2.0.0")
	f.fail = "rimworld"
	d.checkPluginUpdates(t.Context())
	if countEventType(ws, "pluginUpdateCheckFailed") != 1 || countEventType(ws, "pluginUpdated") != 1 ||
		ws.sentProto("pluginDownloadFailed", 0).GetPluginDownloadFailed().GetGameId() != "rimworld" {
		t.Fatalf("periodic partial result: %v", ws.sentEventTypes())
	}
	f.fail = ""
	d.checkPluginUpdates(t.Context())
	if d.pluginGenerations["rimworld"] != 1 || d.pluginGenerations["d2r"] != 1 ||
		countEventType(ws, "pluginUpdated") != 2 {
		t.Fatalf("periodic recovery: %v, %v", ws.sentEventTypes(), d.pluginGenerations)
	}
}

// A failed startup never registered the watcher. A quiet rescan alone
// cannot recover that game.
func TestPluginReadinessRecoveryStartsWatching(t *testing.T) {
	t.Run("current cache", func(t *testing.T) { checkReadinessRecovery(t, "1.0.0") })
	t.Run("same bytes under newer version", func(t *testing.T) { checkReadinessRecovery(t, "2.0.0") })
}

func checkReadinessRecovery(t *testing.T, offered string) {
	t.Helper()
	mgr, cache, f, _ := signedUpdates(t, "d2r")
	ws := newFakeWSClient()
	info := f.manifest["d2r"]
	info.Version = offered
	f.manifest["d2r"] = info
	if err := cache.Write("d2r", "1.0.0", f.files["d2r"], f.files["d2r.sig"]); err != nil {
		t.Fatal(err)
	}
	f.fail = "d2r"
	runner := d2rRunner()
	d := New(d2rConfig(), d2rFS(), newFakeWatcher(), runner, ws, mgr, nil, testLogger())
	if d.ensurePluginReady(t.Context(), "d2r") {
		t.Fatal("broken parser appeared ready")
	}
	if _, err := d.UpdatePlugins(t.Context()); err == nil {
		t.Fatal("cached but rejected parser reported current")
	}
	f.fail = ""
	updated, err := d.UpdatePlugins(t.Context())
	if err != nil || !slices.Equal(updated, []string{"d2r"}) || !d.watchedDirs["/saves/d2r"]["d2r"] ||
		len(runner.calls) != 1 {
		t.Fatalf("recovery: updated=%v err=%v watched=%v calls=%d", updated, err, d.watchedDirs, len(runner.calls))
	}
	d.checkPluginUpdates(t.Context())
	if !cache.HasVersion("d2r", offered) || countEventType(ws, "pluginUpdated") != 1 ||
		ws.sentProto("pluginUpdated", 0).GetPluginUpdated().GetVersion() != offered || len(runner.calls) != 1 {
		t.Fatalf("expected one activation of %s, events=%v calls=%d", offered, ws.sentEventTypes(), len(runner.calls))
	}
}

func TestPluginFailureRetainsActiveSaveUnit(t *testing.T) {
	d, _, _, f, publish := newUpdateDaemon(t)
	publish("2.0.0")
	info := f.manifest["d2r"]
	info.Unit = "directory"
	info.Members = []string{"*.sav"}
	f.manifest["d2r"] = info
	f.fail = "d2r"
	if _, err := d.UpdatePlugins(t.Context()); err == nil {
		t.Fatal("expected failed update")
	}
	if got, ok := d.pluginUnitInfo(t.Context(), "d2r"); !ok || got.Version != "1.0.0" || got.Unit != "" {
		t.Errorf("failed update changed active parser metadata: %+v", got)
	}
	f.fail = ""
	if _, err := d.UpdatePlugins(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, ok := d.pluginUnitInfo(t.Context(), "d2r"); !ok || got.Unit != "directory" || got.Version != "2.0.0" {
		t.Errorf("successful update did not adopt new save unit: %+v", got)
	}
}

func TestPluginReadinessReportsRetainedVersion(t *testing.T) {
	d, ws, cache, f, publish := newUpdateDaemon(t)
	publish("2.0.0")
	delete(f.files, "d2r.sig")
	// Refresh the signed manifest via the regular notification path.
	d.handlePluginAvailable(t.Context(), &pb.PluginAvailable{GameId: "d2r", Version: "2.0.0"})
	if !d.ensurePluginReady(t.Context(), "d2r") {
		t.Fatal("verified older version should remain usable")
	}
	message := ws.sentProto("pluginDownloadFailed", 1).GetPluginDownloadFailed().GetMessage()
	if !strings.Contains(message, "1.0.0") || strings.Contains(message, "2.0.0") {
		t.Errorf("retained version message = %q", message)
	}
	if countEventType(ws, "pluginDownloadFailed") != 2 || countEventType(ws, "pluginUpdated") != 0 ||
		!cache.HasVersion("d2r", "1.0.0") {
		t.Fatalf("readiness masked failed upgrade: events=%v", ws.sentEventTypes())
	}
}

func TestPluginRetainedOfferPreservesRetry(t *testing.T) {
	for _, trigger := range []string{"periodic", "notification"} {
		t.Run(trigger, func(t *testing.T) {
			ctx := t.Context()
			f := newSyncFixture("d2r")
			mgr, _, reg, publish := signedUpdates(t, f.game)
			if err := mgr.EnsurePlugin(ctx, f.game); err != nil {
				t.Fatal(err)
			}
			f.d.plugins = mgr
			publish("2")
			reg.fail = f.game
			f.d.handlePluginAvailable(ctx, &pb.PluginAvailable{GameId: f.game, Version: "2"})
			f.d.announceOnline(ctx)
			msg := f.ws.sentProto("pluginDownloadFailed", 1).GetPluginDownloadFailed()
			if !strings.Contains(msg.GetMessage(), "1.0.0") {
				t.Fatalf("readiness did not retain v1: %v", msg)
			}
			first := f.push(t, 0)
			loads := reg.loads
			reg.fail = ""
			publish("1.0.0")
			if trigger == "periodic" {
				f.d.checkPluginUpdates(ctx)
			} else {
				f.d.handlePluginAvailable(ctx, &pb.PluginAvailable{GameId: f.game, Version: "1.0.0"})
			}
			if reg.loads != loads || f.d.attempts[first.GetPushId()] == nil ||
				countEventType(f.ws, "pluginUpdated") != 0 {
				t.Errorf("unchanged v1: extra loads=%d, outstanding=%d, events=%v",
					reg.loads-loads, len(f.d.attempts), f.ws.sentEventTypes())
			}
			f.tick(t, ackTimeout)
			f.tick(t, time.Second)
			retry := f.persist(t, 1, true)
			if retry.GetPushId() == first.GetPushId() || !proto.Equal(retry.ParsedAt, first.ParsedAt) {
				t.Fatal("retry must refresh only the attempt ID")
			}
			f.checkSettled(t, "A")
		})
	}
}

func TestPluginLocalOverrideReplay(t *testing.T) {
	ctx := t.Context()
	f := newSyncFixture("d2r")
	mgr, _, reg, publish := signedUpdates(t, f.game)
	f.d.plugins = mgr
	dir := t.TempDir()
	mgr.SetLocalDir(dir)
	if err := os.Mkdir(filepath.Join(dir, f.game), 0o700); err != nil {
		t.Fatal(err)
	}
	writeOverride := func() {
		t.Helper()
		for _, suffix := range []string{"", ".sig"} {
			path := filepath.Join(dir, f.game, "parser.wasm"+suffix)
			if err := os.WriteFile(path, reg.files[f.game+suffix], 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	writeOverride()
	f.d.announceOnline(ctx)
	first := f.persist(t, 0, false)
	f.now = f.now.Add(time.Hour)
	f.d.announceOnline(ctx)
	replay := f.push(t, 1)
	if !proto.Equal(replay.ParsedAt, first.ParsedAt) || replay.GetPushId() == first.GetPushId() || reg.loads != 1 {
		t.Errorf("unchanged override: first=%v replay=%v loads=%d", first.ParsedAt, replay.ParsedAt, reg.loads)
	}
	ackPush(t, f.d, f.ws, 0)
	if f.d.attempts[replay.GetPushId()] == nil {
		t.Fatal("retired receipt settled the replay")
	}

	// A parser producing different output must retire the replay and advance
	// the snapshot even when the local save bytes have not changed.
	publish("2")
	f.runner.results[f.game].Summary = "updated summary"
	writeOverride()
	f.d.announceOnline(ctx)
	next := f.push(t, 2)
	if !next.ParsedAt.AsTime().After(replay.ParsedAt.AsTime()) || reg.loads != 2 {
		t.Errorf("replacement: replay=%v next=%v loads=%d", replay.ParsedAt, next.ParsedAt, reg.loads)
	}
	ackPush(t, f.d, f.ws, 1)
	if f.d.attempts[next.GetPushId()] == nil {
		t.Fatal("replay receipt settled the replacement")
	}
	f.persist(t, 2, true)
	f.checkSettled(t, "A")
}

func TestPluginReconnectAfterRejectedUpdate(t *testing.T) {
	f := newSyncFixture("d2r")
	mgr, _, reg, publish := signedUpdates(t, "d2r")
	if err := mgr.EnsurePlugin(t.Context(), f.game); err != nil {
		t.Fatal(err)
	}
	f.d.plugins = mgr
	f.event(t)
	f.persist(t, 0, true)
	publish("2")
	reg.fail = f.game
	f.d.handlePluginAvailable(t.Context(), &pb.PluginAvailable{GameId: f.game, Version: "2"})
	reg.fail = ""
	f.d.announceOnline(t.Context())
	if countEventType(f.ws, "pluginUpdated") != 1 || len(f.runner.calls) != 2 {
		t.Fatalf("reconnect lost activation: %v, parses %d", f.ws.sentEventTypes(), len(f.runner.calls))
	}
}

func TestPluginBatchRetiresScansAtPublication(t *testing.T) {
	d, ws, _, reg, publish := newUpdateDaemon(t)
	publish("2")
	finish := map[string]func(){}
	ws.isConnected = true
	for id := range d.cfg.Games {
		scan := d.beginScan(id, id)
		runner := &blockingRunner{
			started: make(chan struct{}),
			release: make(chan struct{}),
			state:   newFixtureState(id),
		}
		d.runner = runner
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.runScan(t.Context(), scan, id, nil, true)
		}()
		<-runner.started
		finish[id] = func() {
			close(runner.release)
			<-done
		}
		d.monitoring[id] = monitorState{}
		info := reg.manifest[id]
		info.Unit, info.Members = "directory", []string{"new.sav"}
		reg.manifest[id] = info
	}
	reg.afterCommit = func(id string) {
		if got := d.monitoring[id].info; got.Unit != "directory" || !slices.Equal(got.Members, []string{"new.sav"}) {
			t.Errorf("stale member contract for %s: %+v", id, got)
		}
		// A v1 parse finishes after publication, before the rest of the batch.
		finish[id]()
	}
	if got, err := d.UpdatePlugins(t.Context()); err != nil || len(got) != 2 || countEventType(ws, "pushSave") != 0 {
		t.Fatalf("stale publication: %v %v %v", got, err, ws.sentEventTypes())
	}
}

func TestPluginPublicationWaitsForAdmittedSave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("d2r")
		mgr, cache, _, publish := signedUpdates(t, f.game)
		if err := mgr.EnsurePlugin(t.Context(), f.game); err != nil {
			t.Fatal(err)
		}
		w := &pausedWrite{&rotatingConnection{f.ws, 1}, make(chan struct{})}
		f.d.ws, f.d.plugins = w, mgr
		go f.d.parseAndPush(t.Context(), f.game, f.path, "Hammerdin.d2s", nil, true)
		synctest.Wait()
		if len(f.d.attempts) != 1 {
			t.Fatal("save did not reach admission")
		}

		publish("2")
		txn, updates := f.d.pluginTransaction(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := mgr.ActivateAvailable(txn, f.game, "2")
			done <- err
		}()
		synctest.Wait()
		if !cache.HasVersion(f.game, "1.0.0") || len(updates) != 0 {
			t.Error("cache or live parser switched before the admitted v1 save finished")
		}
		close(w.release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !cache.HasVersion(f.game, "2") || updates[f.game].Version != "2" || len(f.d.attempts) != 0 {
			t.Fatal("publication did not retire the v1 attempt")
		}
		f.d.pluginActivated(t.Context(), updates[f.game], updates)
		f.persist(t, 1, true)
	})
}

func TestPluginDirectoryRetryDuringDownload(t *testing.T) {
	f := newSyncFixture("palworld")
	mgr, _, reg, publish := signedUpdates(t, f.game)
	info := reg.manifest[f.game]
	info.Unit, info.Members = unitDirectory, palworldMembers()
	reg.manifest[f.game] = info
	f.d.plugins = mgr
	f.d.announceOnline(t.Context())
	f.push(t, 0)
	f.tick(t, ackTimeout)
	f.now = f.now.Add(time.Second)

	// The v2 offer is file-based. Hold its download under the real manager
	// lock while the control loop dispatches a due v1 directory retry.
	publish("2")
	started, resume := make(chan struct{}), make(chan struct{})
	reg.download = func(url string) {
		if url == f.game {
			close(started)
			<-resume
		}
	}
	reg.fail = f.game
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.d.handlePluginAvailable(t.Context(), &pb.PluginAvailable{GameId: f.game, Version: "2"})
	}()
	<-started
	queue := &fileQueue{jobs: make(map[gamePath]fileJob)}
	f.d.work = queue
	dispatched := make(chan struct{})
	go func() {
		defer close(dispatched)
		f.d.retrySaves(t.Context())
	}()
	select {
	case <-dispatched:
	case <-time.After(time.Second):
		t.Error("retry blocked control processing on the plugin download")
	}
	close(resume)
	<-done
	<-dispatched
	job := queue.pop()
	if !job.directory || !slices.Equal(job.members, info.Members) {
		t.Fatalf("retry lost the active directory contract: %+v", job)
	}
	f.d.processFile(t.Context(), job)
	f.persist(t, 1, true)
}

func TestPluginRescanSurvivesCallerCancellation(t *testing.T) {
	mgr, _, reg, publish := signedUpdates(t, "d2r")
	if err := mgr.EnsurePlugin(t.Context(), "d2r"); err != nil {
		t.Fatal(err)
	}
	f := newSyncFixture("d2r")
	f.d.plugins = mgr
	f.event(t)
	f.persist(t, 0, true)
	publish("2")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reg.afterCommit = func(string) { cancel() }
	if _, err := f.d.UpdatePlugins(ctx); err != nil {
		t.Fatal(err)
	}
	f.persist(t, 1, true)
}

func TestPluginResultLimitParksSave(t *testing.T) {
	f := newSyncFixture("d2r")
	f.runner.errors = map[string]error{f.game: ErrPluginResultTooLarge}
	f.event(t)
	f.tick(t, time.Hour)
	failed := f.ws.sentProto("parseFailed", 0).GetParseFailed()
	if failed.GetErrorType() != pb.ParseErrorType_PARSE_ERROR_TYPE_RESOURCE_LIMIT ||
		!strings.Contains(failed.GetMessage(), "2 MiB") ||
		len(f.runner.calls) != 1 ||
		!strings.Contains(f.d.deliveryStatus().Problem, "2 MiB") {
		t.Fatalf("limit: %v %+v", failed, f.d.deliveryStatus())
	}
}

type stalledPlugins struct {
	fakePluginManager
	started chan struct{}
}

func (m *stalledPlugins) ActivateAvailable(ctx context.Context, _, _ string) (string, error) {
	close(m.started)
	<-ctx.Done()
	return "", ctx.Err()
}

func startStalledDaemon(t *testing.T, d *Daemon) context.CancelFunc {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(time.Second):
			t.Error("daemon did not stop after plugin cancellation")
		}
	})
	return stop
}

func TestPluginPushKeepsLoopResponsive(t *testing.T) {
	ws := newFakeWSClient()
	ws.manualConnect = true
	pm := &stalledPlugins{started: make(chan struct{})}
	d := New(Config{ConfigDir: t.TempDir()}, &fakeFS{}, newFakeWatcher(), nil, ws, pm, nil, testLogger())
	startStalledDaemon(t, d)
	sendPluginCommand(t, ws, &pb.Message{Payload: &pb.Message_PluginAvailable{PluginAvailable: &pb.PluginAvailable{
		GameId: "d2r", Version: "2",
	}}})
	select {
	case <-pm.started:
	case <-time.After(time.Second):
		t.Fatal("plugin notice did not reach the worker")
	}
	sendPluginCommand(t, ws, &pb.Message{Payload: &pb.Message_TestPath{TestPath: &pb.TestPath{GameId: "d2r"}}})
	waitFor(t, func() bool { return countEventType(ws, "testPathResult") == 1 })
}

func (m *stalledPlugins) CheckForUpdates(ctx context.Context) ([]pluginmgr.Activation, error) {
	close(m.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestPluginManualCheckCanceledByShutdown(t *testing.T) {
	ws := newFakeWSClient()
	ws.manualConnect = true
	pm := &stalledPlugins{started: make(chan struct{})}
	cfg := d2rConfig()
	cfg.ConfigDir = t.TempDir()
	d := New(cfg, d2rFS(), newFakeWatcher(), d2rRunner(), ws, pm, nil, testLogger())
	d.hasAnnounced = true
	stop := startStalledDaemon(t, d)
	request, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := d.UpdatePlugins(request); result <- err }()
	select {
	case <-pm.started:
	case err := <-result:
		t.Fatalf("manual check returned before registry call: %v", err)
	case <-time.After(time.Second):
		t.Fatal("manual check did not reach the registry")
	}
	ws.signalConnected()
	waitFor(t, func() bool { return countEventType(ws, "sourceOnline") == 1 })
	stop()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("manual check: %v", err)
		}
	case <-time.After(time.Second):
		cancel()
		t.Error("manual update outlived daemon shutdown")
	}
}

func TestPartialResultCannotClearNamedSave(t *testing.T) {
	f := newSyncFixture("d2r")
	f.event(t)
	f.persist(t, 0, true)
	f.edit("B")
	state := &GameState{Sections: map[string]Section{}}
	f.runner.results[f.game] = state
	f.event(t)
	if countEventType(f.ws, "pushSave") != 1 || countEventType(f.ws, "parseFailed") != 1 {
		t.Fatal("result without identity cleared previously named save")
	}
	state.Identity.GameID = f.game
	f.event(t)
	if p := f.persist(t, 1, true); p.Identity.Name != "Hero" || len(f.stored) != 0 {
		t.Fatal("explicit empty result with known game must retain sticky save identity")
	}
}

// Hold the plugin worker on an unrelated signed download while the event
// loop continues to handle live edits, receipts and configuration changes.
func holdPluginDownload(t *testing.T, f *syncFixture) chan struct{} {
	t.Helper()
	d, ws := f.d, f.ws
	d.allowedSaveRoots = testAllSaveRoots()
	mgr, _, reg, _ := signedUpdates(t, "rimworld", "other", f.game)
	d.plugins = mgr
	started, resume := make(chan struct{}), make(chan struct{})
	reg.download = func(url string) {
		if url == "rimworld" {
			close(started)
			select {
			case <-resume:
			case <-t.Context().Done():
			}
		}
	}
	done := make(chan error, 1)
	go func() { done <- d.eventLoop(t.Context()) }()
	t.Cleanup(func() {
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	sendPluginCommand(t, ws, &pb.Message{Payload: &pb.Message_PluginAvailable{PluginAvailable: &pb.PluginAvailable{
		GameId: "rimworld", Version: "1.0.0",
	}}})
	<-started
	return resume
}

func TestPluginEnrollmentDuringDownload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("d2r")
		f.event(t)
		d, ws := f.d, f.ws
		resume := holdPluginDownload(t, f)
		cfg := &pb.ConfigUpdate{Games: map[string]*pb.GameConfig{
			f.game:  {Enabled: true, SavePath: "/saves/d2r", FileExtensions: []string{".d2s"}},
			"other": {Enabled: true, SavePath: "/saves/d2r", FileExtensions: []string{".sav"}},
		}}
		sendPluginCommand(t, ws, &pb.Message{Payload: &pb.Message_ConfigUpdate{ConfigUpdate: cfg}})
		ws.receive(ackBytes(t, f.push(t, 0)))
		time.Sleep(65 * time.Second)
		synctest.Wait()
		if d.lastPushedSectionHashes[f.key()] == nil || countEventType(ws, "sourceHeartbeat") != 2 {
			t.Errorf("enrollment stalled ACK or heartbeat: %v", ws.sentEventTypes())
		}
		if countEventType(ws, "configResult") != 0 {
			t.Error("reported readiness before download completed")
		}
		close(resume)
		synctest.Wait()
		if !configResultGame(t, ws, "other").Success || !d.Status().Games["other"].Watching {
			t.Errorf("enrollment did not resume: %v", ws.sentEventTypes())
		}
	})
}

func TestPluginReenrollAfterRemoval(t *testing.T) {
	for _, scenario := range []string{"reconnect", "pending config", "pending sibling"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSyncFixture("d2r")
				d, ws := f.d, f.ws
				resume := holdPluginDownload(t, f)
				games := map[string]*pb.GameConfig{
					f.game: {Enabled: true, SavePath: "/saves/d2r", FileExtensions: []string{".d2s"}},
				}
				enabled := &pb.Message{Payload: &pb.Message_ConfigUpdate{ConfigUpdate: &pb.ConfigUpdate{Games: games}}}
				if scenario == "pending sibling" {
					// The watched game is already ready, but its reply is waiting for another game.
					games["other"] = &pb.GameConfig{
						Enabled:        true,
						SavePath:       "/saves/d2r",
						FileExtensions: []string{".sav"},
					}
				} else {
					ws.signalConnected()
					synctest.Wait()
				}
				if scenario != "reconnect" {
					sendPluginCommand(t, ws, enabled)
					synctest.Wait()
				}
				f.event(t)
				synctest.Wait()
				push := f.push(t, 0)
				removed := &pb.PushSaveResult{
					GameId: push.GameId, PushId: push.PushId, Error: pb.PushSaveError_PUSH_SAVE_ERROR_GAME_REMOVED,
				}
				sendPluginCommand(t, ws, &pb.Message{Payload: &pb.Message_PushSaveResult{PushSaveResult: removed}})
				synctest.Wait()
				if _, ok := d.Status().Games[f.game]; ok {
					t.Error("removed game still enrolled")
				}
				if replied := countEventType(ws, "configResult") != 0; replied != (scenario == "pending config") {
					t.Errorf("unexpected config reply timing: %v", ws.sentEventTypes())
				}

				// Drain the retired check while absent, then retry on the same socket.
				close(resume)
				synctest.Wait()
				replies := 0
				if scenario != "reconnect" {
					replies++
					result := ws.sentProto("configResult", 0).GetConfigResult().GetResults()
					if result[f.game].GetError() == "" || result[f.game].GetSuccess() {
						t.Errorf("missing removal failure for pending config: %v", result)
					}
					if scenario == "pending sibling" && !result["other"].GetSuccess() {
						t.Errorf("lost sibling result: %v", result)
					}
				}
				sendPluginCommand(t, ws, enabled)
				synctest.Wait()
				result := ws.sentProto("configResult", replies).GetConfigResult().GetResults()[f.game]
				if !result.GetSuccess() || countEventType(ws, "configResult") != replies+1 ||
					!d.Status().Games[f.game].Watching || countEventType(ws, "pushSave") != 2 {
					t.Errorf("identical re-enrollment did not resume delivery: %v", ws.sentEventTypes())
				}

				// A duplicate removal for the old upload must not retire the new watch or push.
				fresh := f.push(t, 1)
				sendPluginCommand(t, ws, &pb.Message{Payload: &pb.Message_PushSaveResult{PushSaveResult: removed}})
				synctest.Wait()
				if status := d.Status(); !status.Games[f.game].Watching || status.Delivery.Pending != 1 {
					t.Fatalf("late removal affected re-enrollment: %+v", status)
				}
				ws.receive(ackBytes(t, fresh))
				synctest.Wait()
				if d.Status().Delivery != (DeliveryStatus{}) || d.lastPushedSectionHashes[f.key()] == nil {
					t.Fatal("fresh receipt did not confirm the re-enrolled save")
				}
			})
		})
	}
}

func TestPluginPendingReadiness(t *testing.T) {
	for _, action := range []string{"disable", "replace socket", "rescan"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSyncFixture("d2r")
				d, ws := f.d, f.ws
				clear(d.watchedDirs)
				clear(d.cfg.Games)
				d.allowedSaveRoots = testAllSaveRoots()
				socket := &rotatingConnection{ws, 0}
				mgr, _, reg, _ := signedUpdates(t, f.game)
				d.ws, d.plugins = socket, mgr
				started, resume := make(chan struct{}), make(chan struct{})
				reg.download = func(url string) {
					if url == f.game {
						close(started)
						<-resume
					}
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go func() { _ = d.eventLoop(ctx) }()
				enabled := &pb.Message{Payload: &pb.Message_ConfigUpdate{ConfigUpdate: &pb.ConfigUpdate{
					Games: map[string]*pb.GameConfig{
						f.game: {Enabled: true, SavePath: "/saves/d2r", FileExtensions: []string{".d2s"}},
					},
				}}}
				sendPluginCommand(t, ws, enabled)
				<-started
				synctest.Wait()
				switch action {
				case "disable":
					remove := &pb.Message_ConfigUpdate{ConfigUpdate: &pb.ConfigUpdate{}}
					sendPluginCommand(t, ws, &pb.Message{Payload: remove})
				case "replace socket":
					socket.generation++
				case "rescan":
					sendPluginCommand(t, ws, enabled)
					rescan := &pb.Message_RescanGame{RescanGame: &pb.RescanGame{GameId: f.game}}
					sendPluginCommand(t, ws, &pb.Message{Payload: rescan})
				}
				synctest.Wait()
				if countEventType(ws, "scanStarted") != 0 || len(f.runner.calls) != 0 {
					t.Errorf("scanned before activation: %v", ws.sentEventTypes())
				}
				close(resume)
				synctest.Wait()
				switch action {
				case "rescan":
					if !configResultGame(t, ws, f.game).Success || len(f.runner.calls) != 1 {
						t.Fatalf("missing or duplicate initial scan: %v", ws.sentEventTypes())
					}
				case "disable", "replace socket":
					want := 0
					if action == "disable" {
						want = 1 // reply to the empty replacement config
					}
					if countEventType(ws, "configResult") != want || countEventType(ws, "scanStarted") != 0 ||
						len(d.watchedDirs) != 0 || len(f.runner.calls) != 0 {
						t.Fatalf("retired enrollment published: %v", ws.sentEventTypes())
					}
				}
			})
		})
	}
}

func sendPluginCommand(t *testing.T, ws *fakeWSClient, msg *pb.Message) {
	t.Helper()
	data, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	ws.receive(data)
}

func TestPluginPromotionAllowsReceiptsAndHeartbeats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("d2r")
		f.event(t)
		ack := ackBytes(t, f.push(t, 0))
		d := f.d
		scan := d.beginScan("other", "old.sav")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() { _ = d.eventLoop(ctx) }()
		synctest.Wait()

		resume := make(chan struct{})
		done := make(chan error, 1)
		d.pluginQueue.enqueue(pluginJob{kind: "poll"}, func() {
			done <- d.publishPlugin("other", nil, func() error {
				<-resume
				return nil
			})
		})
		synctest.Wait()
		f.ws.receive(ack)
		status := make(chan DaemonStatus, 1)
		go func() { status <- d.Status() }()
		time.Sleep(65 * time.Second)
		synctest.Wait()
		select {
		case <-status:
		default:
			close(resume)
			t.Fatal("status blocked on promotion")
		}
		if d.lastPushedSectionHashes[f.key()] == nil || countEventType(f.ws, "sourceHeartbeat") != 2 {
			t.Errorf("promotion stalled ACK or heartbeat: %v", f.ws.sentEventTypes())
		}
		if d.sendScanMessage(ctx, scan, &pb.Message{}) {
			t.Error("admitted old parser frame during promotion")
		}
		close(resume)
		if err := <-done; err != nil || d.pluginGenerations["other"] != 1 {
			t.Fatalf("publication failed: %v", err)
		}
	})
}

func TestFailedPluginPromotionPreservesSave(t *testing.T) {
	f := newSyncFixture("d2r")
	f.event(t)
	errRename := errors.New("rename failed")
	if err := f.d.publishPlugin(f.game, nil, func() error { return errRename }); !errors.Is(err, errRename) {
		t.Fatal(err)
	}
	f.persist(t, 0, true)
	f.checkSettled(t, "A")
	f.edit("B")
	f.event(t)
	f.persist(t, 1, true)
	f.checkSettled(t, "B")
}

func TestPluginUnenrollmentDropsMissingRequest(t *testing.T) {
	ctx := t.Context()
	f := newSyncFixture("d2r")
	mgr, cache, reg, publish := signedUpdates(t, f.game)
	f.d.plugins = mgr
	delete(reg.manifest, f.game)
	f.d.announceOnline(ctx)
	if !f.d.needsPluginRetry(f.game) {
		t.Fatal("expected failed readiness")
	}
	if _, err := f.d.UpdatePlugins(ctx); err == nil {
		t.Fatal("missing enrolled plugin reported current")
	}
	f.d.handleConfigUpdate(ctx, &pb.ConfigUpdate{})
	failed := countEventType(f.ws, "pluginDownloadFailed")
	if got, err := f.d.UpdatePlugins(ctx); err != nil || len(got) != 0 {
		t.Fatalf("removed game still pending: %v %v", got, err)
	}
	f.d.checkPluginUpdates(ctx)
	publish("1")
	reg.download = func(url string) { t.Errorf("downloaded %s after unenrollment", url) }
	f.d.checkPluginUpdates(ctx)
	if reg.loads != 0 || cache.HasVersion(f.game, "1") || countEventType(f.ws, "pluginDownloadFailed") != failed {
		t.Fatalf("unexpected work for removed game: loads=%d events=%v", reg.loads, f.ws.sentEventTypes())
	}
}

func TestPluginReadinessRecoversUnchangedParser(t *testing.T) {
	ctx := t.Context()
	f := newSyncFixture("d2r")
	mgr, _, reg, publish := signedUpdates(t, f.game)
	f.d.plugins = mgr
	f.d.announceOnline(ctx)
	f.persist(t, 0, true)

	publish("2")
	info := reg.manifest[f.game]
	info.MinDaemonVersion = "2"
	reg.manifest[f.game] = info
	f.d.checkPluginUpdates(ctx)
	root := filepath.FromSlash("/saves/replacement")
	f.fs.dirs[root] = []string{"Hero.d2s"}
	f.path = filepath.Join(root, "Hero.d2s")
	f.member = f.path
	f.edit("B")
	f.d.handleConfigUpdate(ctx, &pb.ConfigUpdate{Games: map[string]*pb.GameConfig{
		f.game: {SavePath: root, Enabled: true, FileExtensions: []string{".d2s"}},
	}})
	if !f.d.needsPluginRetry(f.game) || f.d.Status().Games[f.game].Watching || len(f.runner.calls) != 1 {
		t.Fatalf("gated enrollment: %+v", f.d.Status())
	}

	publish("1.0.0")
	generation := f.d.pluginGenerations[f.game]
	f.d.checkPluginUpdates(ctx)
	if f.d.needsPluginRetry(f.game) || !f.d.watchedDirs[root][f.game] || reg.loads != 1 ||
		f.d.pluginGenerations[f.game] != generation || countEventType(f.ws, "pluginUpdated") != 1 {
		t.Fatalf("recovery changed parser or missed new watch: %+v %v", f.d.Status(), f.ws.sentEventTypes())
	}
	f.persist(t, 1, true)
	f.d.reconcile(ctx)
	f.edit("C")
	f.event(t)
	f.persist(t, 2, true)
	f.checkSettled(t, "C")
}

func installLocalOverride(t *testing.T, mgr *pluginmgr.Manager, reg *updateFixture, game string, local []byte) string {
	t.Helper()
	dir := t.TempDir()
	mgr.SetLocalDir(dir)
	gameDir := filepath.Join(dir, game)
	if err := os.Mkdir(gameDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(gameDir, "parser.wasm")
	if err := os.WriteFile(path, local, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".sig", signing.Sign(reg.key, local), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPluginLocalSignatureRepairRestoresReadiness(t *testing.T) {
	ctx := t.Context()
	f := newSyncFixture("d2r")
	mgr, _, reg, _ := signedUpdates(t, f.game)
	f.d.plugins = mgr
	local := []byte("local parser")
	path := installLocalOverride(t, mgr, reg, f.game, local)
	if err := mgr.EnsurePlugin(ctx, f.game); err != nil {
		t.Fatal(err)
	}
	clear(f.d.watchedDirs)
	if err := os.WriteFile(path+".sig", reg.files[f.game+".sig"], 0o600); err != nil {
		t.Fatal(err)
	}
	f.d.announceOnline(ctx)
	if _, err := f.d.UpdatePlugins(ctx); err == nil || !f.d.needsPluginRetry(f.game) || len(f.runner.calls) != 0 {
		t.Fatalf("signature failure masked: %v events=%v", err, f.ws.sentEventTypes())
	}
	if err := os.WriteFile(path+".sig", signing.Sign(reg.key, local), 0o600); err != nil {
		t.Fatal(err)
	}
	updates, err := f.d.UpdatePlugins(ctx)
	if err != nil || len(updates) != 0 || reg.loads != 1 || f.d.needsPluginRetry(f.game) ||
		!f.d.Status().Games[f.game].Watching || countEventType(f.ws, "pluginUpdated") != 0 {
		t.Fatalf("signature repair: %v %v status=%+v", updates, err, f.d.Status())
	}
	f.persist(t, 0, true)
}

func TestPluginRestoreReparsesConfirmedLocalSave(t *testing.T) {
	ctx := t.Context()
	f := newSyncFixture("d2r")
	mgr, _, reg, _ := signedUpdates(t, f.game)
	if err := mgr.EnsurePlugin(ctx, f.game); err != nil {
		t.Fatal(err)
	}
	f.d.plugins = mgr
	local := []byte("local parser")
	path := installLocalOverride(t, mgr, reg, f.game, local)
	reg.afterCommit = func(id string) { f.runner.results[id].Summary = reg.loaded }
	f.d.announceOnline(ctx)
	if got := f.persist(t, 0, true).Summary; got != string(local) {
		t.Fatalf("local summary = %q", got)
	}
	generation := f.d.pluginGenerations[f.game]
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	delete(reg.manifest, f.game)
	f.d.checkPluginUpdates(ctx)
	f.d.announceOnline(ctx)
	if got := f.persist(t, 1, true).Summary; got != string(reg.files[f.game]) ||
		f.d.pluginGenerations[f.game] != generation+1 || len(f.runner.calls) != 2 {
		t.Fatalf("restored parser: summary=%q generations=%v calls=%d", got, f.d.pluginGenerations, len(f.runner.calls))
	}
	f.checkSettled(t, "A")
}

func TestPluginDelayedHintForCurrentParser(t *testing.T) {
	ctx := t.Context()
	mgr, _, reg, publish := signedUpdates(t, "d2r")
	publish("3")
	if err := mgr.EnsurePlugin(ctx, "d2r"); err != nil {
		t.Fatal(err)
	}
	f := newSyncFixture("d2r")
	f.d.plugins = mgr
	reg.download = func(url string) { t.Errorf("unexpected download %s", url) }
	hint := &pb.PluginAvailable{GameId: f.game, Version: "2"}
	f.d.handlePluginAvailable(ctx, hint)
	if reg.loads != 1 || len(f.ws.sentEventTypes()) != 0 || f.d.pluginGenerations[f.game] != 0 {
		t.Fatalf("delayed hint: loads=%d events=%v", reg.loads, f.ws.sentEventTypes())
	}
	// Even at the same version and hash, changed input rules are not current.
	info := reg.manifest[f.game]
	info.Unit = "directory"
	reg.manifest[f.game] = info
	f.d.handlePluginAvailable(ctx, hint)
	if reg.loads != 1 || countEventType(f.ws, "pluginDownloadFailed") != 1 {
		t.Fatalf("mismatched offer: loads=%d events=%v", reg.loads, f.ws.sentEventTypes())
	}
}
