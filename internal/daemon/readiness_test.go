package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

func enrollmentCommand(path string) *pb.Message {
	return &pb.Message{
		Payload: &pb.Message_ConfigUpdate{ConfigUpdate: &pb.ConfigUpdate{Games: map[string]*pb.GameConfig{
			"d2r": {Enabled: true, SavePath: path, FileExtensions: []string{".d2s"}},
		}}},
	}
}

func TestRetryFailedEnrollment(t *testing.T) {
	for _, action := range []string{"config", "rescan"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSyncFixture("d2r")
				d, ws := f.d, f.ws
				clear(d.cfg.Games)
				clear(d.watchedDirs)
				d.allowedSaveRoots = []string{"/saves"}
				mgr, _, reg, _ := signedUpdates(t, f.game)
				d.plugins, reg.fail = mgr, f.game
				go func() { _ = d.eventLoop(t.Context()) }()
				cmd := enrollmentCommand("/saves/d2r")
				sendPluginCommand(t, ws, cmd)
				synctest.Wait()
				if configResultGame(t, ws, f.game).GetSuccess() || reg.loads != 1 {
					t.Fatal("expected initial loader failure")
				}
				if action == "rescan" {
					cmd = &pb.Message{Payload: &pb.Message_RescanGame{RescanGame: &pb.RescanGame{GameId: f.game}}}
				}
				sendPluginCommand(t, ws, cmd)
				synctest.Wait()
				if reg.loads != 2 || f.fs.readFileCount != 0 || len(f.runner.calls) != 0 ||
					len(d.watchedDirs) != 0 || countEventType(ws, "watching") != 0 {
					t.Errorf("must retry before monitoring, loads %d, events %v", reg.loads, ws.sentEventTypes())
				}
				if action == "config" &&
					ws.sentProto("configResult", 1).GetConfigResult().GetResults()[f.game].GetError() == "" {
					t.Error("repeat config did not report continued failure")
				}
				reg.fail = ""
				sendPluginCommand(t, ws, cmd)
				synctest.Wait()
				if reg.loads != 3 || len(f.runner.calls) != 1 || !d.Status().Games[f.game].Watching ||
					countEventType(ws, "pushSave") != 1 {
					t.Errorf("retry did not restore delivery, loads %d, events %v", reg.loads, ws.sentEventTypes())
				}
				if action == "config" &&
					!ws.sentProto("configResult", 2).GetConfigResult().GetResults()[f.game].GetSuccess() {
					t.Error("missing successful retry result")
				}
			})
		})
	}
}

func TestGlobAdmissionBeforeEnumeration(t *testing.T) {
	for _, cmd := range []*pb.Message{enrollmentCommand("/other/*/*"), testPathCommand("/other/*/*")} {
		f := newSyncFixture("d2r")
		f.d.allowedSaveRoots = []string{"/saves"}
		f.fs.dirs["/other"] = []string{"slot"}
		f.fs.dirs["/other/slot"] = nil
		f.d.dispatchCommand(t.Context(), 0, cmd)
		if len(f.fs.readDirCalls) != 0 {
			t.Errorf("%T enumerated %v before refusal", cmd.Payload, f.fs.readDirCalls)
		}
	}
}

func testPathCommand(path string) *pb.Message {
	return &pb.Message{Payload: &pb.Message_TestPath{TestPath: &pb.TestPath{GameId: "d2r", Path: path}}}
}

func TestSlowPathCommands(t *testing.T) {
	for _, cmd := range []*pb.Message{enrollmentCommand("/saves/d2r/*/*"), testPathCommand("/saves/d2r/*/*"), testPathCommand("/saves/d2r")} {
		t.Run(fmt.Sprintf("%T", cmd.Payload), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSyncFixture("d2r")
				f.event(t)
				f.fs.dirs["/saves/d2r"] = []string{"account"}
				f.fs.dirs["/saves/d2r/account"] = []string{"slot"}
				tree := &pausedInventory{f.fs, make(chan struct{}), make(chan struct{})}
				f.d.fs, f.d.allowedSaveRoots = tree, []string{"/saves"}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- f.d.eventLoop(ctx) }()
				sendPluginCommand(t, f.ws, cmd)
				synctest.Wait()
				select {
				case <-tree.started:
				default:
					close(tree.release)
					t.Fatal("lookup did not start")
				}
				f.ws.receive(ackBytes(t, f.push(t, 0)))
				time.Sleep(heartbeatInterval + time.Second)
				synctest.Wait()
				if f.d.lastPushedSectionHashes[f.key()] == nil || countEventType(f.ws, "sourceHeartbeat") == 0 {
					t.Error("lookup blocked receipt or heartbeat")
				}
				cancel()
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Error("lookup blocked shutdown")
				}
				close(tree.release)
				synctest.Wait()
				if len(f.fs.readDirCalls) != 1 || countEventType(f.ws, "configResult") != 0 ||
					countEventType(f.ws, "testPathResult") != 0 {
					t.Errorf(
						"canceled command kept walking or replied: %v %v",
						f.fs.readDirCalls,
						f.ws.sentEventTypes(),
					)
				}
			})
		})
	}
}

type heldDiscovery struct {
	fakePluginManager
	release chan struct{}
}

func (p *heldDiscovery) Manifests(ctx context.Context) (map[string]pluginmgr.PluginInfo, error) {
	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return p.manifests, nil
}

func TestReconnectDuringDiscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("d2r")
		clear(f.d.cfg.Games)
		f.d.hasAnnounced = false
		socket := &rotatingConnection{f.ws, 1}
		pm := &heldDiscovery{release: make(chan struct{})}
		pm.manifests = map[string]pluginmgr.PluginInfo{
			f.game: {DefaultPaths: map[string]string{runtime.GOOS: "/saves/d2r"}},
		}
		f.d.ws, f.d.plugins = socket, pm
		go func() { _ = f.d.eventLoop(t.Context()) }()
		f.ws.signalConnected()
		synctest.Wait()
		socket.generation++
		f.ws.signalConnected()
		synctest.Wait()
		close(pm.release)
		synctest.Wait()
		games := f.ws.sentProto("gamesDiscovered", 0).GetGamesDiscovered().GetGames()
		if len(games) != 1 || games[0].GameId != f.game {
			t.Errorf("discovery lost on reconnect: %v", f.ws.sentEventTypes())
		}
		socket.generation++
		f.ws.signalConnected()
		synctest.Wait()
		if countEventType(f.ws, "gamesDiscovered") != 1 {
			t.Fatal("expected one successful automatic discovery")
		}
	})
}

func TestBoundedPluginNotices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("d2r")
		resume := holdPluginDownload(t, f)
		defer close(resume)
		for i := range 256 {
			sendPluginCommand(
				t,
				f.ws,
				&pb.Message{Payload: &pb.Message_PluginAvailable{PluginAvailable: &pb.PluginAvailable{
					GameId: fmt.Sprintf("other-%d", i), Version: "1",
				}}},
			)
		}
		synctest.Wait()
		jobs := f.d.pluginQueue.jobs
		if len(jobs) != maxPluginNotices+1 || jobs[pluginJob{kind: "poll"}] == nil {
			t.Errorf("expected bounded notices and a single overflow check, got %d jobs", len(jobs))
		}
	})
}

func TestUnchangedEnrollmentCache(t *testing.T) {
	f := newSyncFixture("d2r")
	d := f.d
	d.configDir, d.cfg.SourceUUID = t.TempDir(), "fixture"
	d.allowedSaveRoots = []string{"/saves"}
	cmd := enrollmentCommand("/saves/d2r")
	cache := filepath.Join(d.configDir, configCacheFile)
	d.dispatchCommand(t.Context(), 0, cmd)
	stamp := time.Unix(1000000000, 0)
	if err := os.Chtimes(cache, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		d.announceOnline(t.Context())
		d.dispatchCommand(t.Context(), 0, cmd)
	}
	if info, err := os.Stat(cache); err != nil || !info.ModTime().Equal(stamp) {
		t.Errorf("unchanged cache rewritten: %v %v", info, err)
	}
	cmd.GetConfigUpdate().Games[f.game].Enabled = false
	d.dispatchCommand(t.Context(), 0, cmd)
	if game, ok := loadConfigCache(d.configDir, d.cfg.SourceUUID)[f.game]; !ok || game.Enabled {
		t.Error("disable was not persisted")
	}
}

// A receipt can overtake an older lookup. It must remain authoritative
// until a later configuration arrives, even when that update is identical.
func TestRemovalDuringConfigLookup(t *testing.T) {
	for _, reason := range []pb.PushSaveError{
		pb.PushSaveError_PUSH_SAVE_ERROR_GAME_REMOVED,
		pb.PushSaveError_PUSH_SAVE_ERROR_SAVE_REMOVED,
	} {
		t.Run(reason.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSyncFixture("d2r")
				f.event(t)
				push := f.push(t, 0)
				tree := &pausedInventory{f.fs, make(chan struct{}), make(chan struct{})}
				f.d.fs = tree
				go func() { _ = f.d.eventLoop(t.Context()) }()
				cmd := enrollmentCommand("/saves/d2r")
				cmd.GetConfigUpdate().Games["other"] = &pb.GameConfig{Enabled: true, SavePath: "/saves/d2r/*"}
				sendPluginCommand(t, f.ws, cmd)
				synctest.Wait()
				select {
				case <-tree.started:
				default:
					t.Error("config lookup did not start")
				}
				sendPluginCommand(
					t,
					f.ws,
					&pb.Message{Payload: &pb.Message_PushSaveResult{PushSaveResult: &pb.PushSaveResult{
						GameId: push.GameId, PushId: push.PushId, Error: reason,
					}}},
				)
				synctest.Wait()
				close(tree.release)
				synctest.Wait()
				_, enrolled := f.d.Status().Games[f.game]
				if enrolled != (reason == pb.PushSaveError_PUSH_SAVE_ERROR_SAVE_REMOVED) ||
					countEventType(f.ws, "pushSave") != 1 || countEventType(f.ws, "configResult") != 1 {
					t.Errorf("older config undid removal: %v", f.ws.sentEventTypes())
				}
				sendPluginCommand(t, f.ws, cmd)
				synctest.Wait()
				if countEventType(f.ws, "pushSave") != 2 || countEventType(f.ws, "configResult") != 2 {
					t.Errorf("fresh config did not restore delivery: %v", f.ws.sentEventTypes())
				}
			})
		})
	}
}

func TestFailedEnrollmentCacheWriteRetries(t *testing.T) {
	f := newSyncFixture("d2r")
	d := f.d
	d.configDir, d.cfg.SourceUUID = t.TempDir(), "fixture"
	path := filepath.Join(d.configDir, configCacheFile)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := enrollmentCommand("/saves/d2r")
	d.dispatchCommand(t.Context(), 0, cmd)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	d.dispatchCommand(t.Context(), 0, cmd)
	if !loadConfigCache(d.configDir, d.cfg.SourceUUID)[f.game].Enabled {
		t.Error("identical config failed to retry a cache write")
	}
}

func TestConfigReusesPathLookup(t *testing.T) {
	f := newSyncFixture("palworld")
	cfg := f.d.cfg.Games[f.game]
	clear(f.d.cfg.Games)
	clear(f.d.watchedDirs)
	// Hold the inventory to measure just the path work for the config reply.
	f.d.sweeps = &scanQueue{requests: make(map[string]scanRequest), initial: make(map[string]bool)}
	f.d.handleConfigUpdate(t.Context(), &pb.ConfigUpdate{Games: map[string]*pb.GameConfig{
		f.game: {Enabled: true, SavePath: cfg.SavePath, ExcludeDirs: cfg.ExcludeDirs},
	}})
	if !configResultGame(t, f.ws, f.game).Success || !f.d.sweeps.initial[f.game] || len(f.fs.readDirCalls) != 2 {
		t.Errorf("expected one walk of the two glob segments before inventory, got %v", f.fs.readDirCalls)
	}
}
