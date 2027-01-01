package daemon

import (
	"context"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/wsconn"
)

func TestDiscoveryFixedRootAdmission(t *testing.T) {
	for _, unit := range []string{"file", unitDirectory} {
		t.Run(unit, func(t *testing.T) {
			f := newSyncFixture("d2r")
			other := filepath.FromSlash("/other")
			f.fs.dirs[other] = []string{"Hero.d2s"}
			f.fs.files[filepath.Join(other, "Hero.d2s")] = []byte("fixture")
			f.d.plugins = &fakePluginManager{manifests: map[string]pluginmgr.PluginInfo{
				f.game: {
					Unit: unit, DefaultPaths: map[string]string{runtime.GOOS: other},
					FileExtensions: []string{".d2s"}, Members: []string{"Hero.d2s"},
				},
			}}
			if !f.d.discoverGames(t.Context()) {
				t.Fatal("missing discovery reply")
			}
			reply := f.ws.sentProto("gamesDiscovered", 0).GetGamesDiscovered()
			if reply == nil || len(reply.Games) != 0 || len(f.fs.readDirCalls) != 0 {
				t.Fatalf("outside root enumerated or reported: %v, %v", f.fs.readDirCalls, reply)
			}
			f.d.allowedSaveRoots = []string{other}
			f.d.discoverGames(t.Context())
			games := f.ws.sentProto("gamesDiscovered", 1).GetGamesDiscovered().GetGames()
			if len(games) != 1 || games[0].Path != other || games[0].FileCount != 1 {
				t.Fatalf("expected one allowed save, got %v", games)
			}
		})
	}
}

func pausedDiscoveryFixture() (*syncFixture, *pausedInventory) {
	f := newSyncFixture("d2r")
	clear(f.d.cfg.Games)
	clear(f.d.watchedDirs)
	f.d.hasAnnounced = false
	f.fs.dirs["/saves/live"] = []string{"Hero.d2s"}
	f.fs.files[filepath.Join("/saves/live", "Hero.d2s")] = []byte("fixture")
	tree := &pausedInventory{f.fs, make(chan struct{}), make(chan struct{})}
	f.d.fs = tree
	return f, tree
}

func waitForPausedRead(t *testing.T, tree *pausedInventory) {
	t.Helper()
	synctest.Wait()
	select {
	case <-tree.started:
	default:
		t.Fatal("expected blocked directory read")
	}
}

func discoveryLinkCommand() *pb.Message {
	return &pb.Message{Payload: &pb.Message_SourceLinked{SourceLinked: &pb.SourceLinked{UserUuid: "fixture"}}}
}

func TestRetiredPathQueue(t *testing.T) {
	for _, name := range []string{"probe", "full"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, tree := pausedDiscoveryFixture()
				socket := &rotatingConnection{f.ws, 1}
				f.d.ws = socket
				confirmed := false
				f.d.SetLinkCallbacks(LinkCallbacks{OnLinked: func() { confirmed = true }})
				go func() { _ = f.d.eventLoop(t.Context()) }()
				send := func(msg *pb.Message) {
					t.Helper()
					data, err := proto.Marshal(msg)
					if err != nil {
						t.Fatal(err)
					}
					socket.messages <- wsconn.Frame{Session: socket.Session(), Data: data}
				}
				send(testPathCommand("/saves/d2r"))
				waitForPausedRead(t, tree)
				if name == "full" {
					for range maxPathCommands - 1 {
						send(testPathCommand("/saves/live"))
					}
					synctest.Wait()
					if len(f.d.paths) != maxPathCommands {
						t.Error("expected a full path queue before reconnect")
					}
				}
				socket.generation++
				socket.signalConnected()
				synctest.Wait()
				send(discoveryLinkCommand())
				send(enrollmentCommand("/saves/live"))
				time.Sleep(2 * time.Second)
				synctest.Wait()
				result := f.ws.sentProto("configResult", 0).GetConfigResult().GetResults()[f.game]
				if !confirmed || !result.GetSuccess() || countEventType(f.ws, "pushSave") != 1 {
					t.Errorf(
						"retired queue blocked new session: confirmed=%t, events=%v",
						confirmed,
						f.ws.sentEventTypes(),
					)
				}
				close(tree.release)
				synctest.Wait()
				if countEventType(f.ws, "testPathResult") != 0 || countEventType(f.ws, "configResult") != 1 {
					t.Errorf("retired command disturbed new queue: %v", f.ws.sentEventTypes())
				}
			})
		})
	}
}

func TestPathQueueAcknowledgment(t *testing.T) {
	for _, kind := range []string{"rescans", "probes"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSyncFixture("d2r")
				f.d.now = time.Now
				f.event(t)
				tree := &pausedInventory{f.fs, make(chan struct{}), make(chan struct{})}
				defer close(tree.release)
				f.d.fs = tree
				go func() { _ = f.d.eventLoop(t.Context()) }()
				sendPluginCommand(t, f.ws, testPathCommand("/saves/d2r"))
				waitForPausedRead(t, tree)
				cmd := testPathCommand("/saves/other")
				if kind == "rescans" {
					cmd = &pb.Message{Payload: &pb.Message_RescanGame{RescanGame: &pb.RescanGame{GameId: "other"}}}
				}
				for range maxPathCommands - 1 {
					sendPluginCommand(t, f.ws, cmd)
				}
				synctest.Wait()
				if kind == "rescans" && len(f.d.paths) != 2 {
					t.Errorf("expected one queued retry, got %d commands", len(f.d.paths))
				}
				f.ws.receive(ackBytes(t, f.push(t, 0)))
				time.Sleep(32 * time.Second)
				synctest.Wait()
				if f.d.lastPushedSectionHashes[f.key()] == nil || countEventType(f.ws, "pushSave") != 1 {
					t.Errorf("timely receipt did not settle original attempt: %v", f.ws.sentEventTypes())
				}
			})
		})
	}
}

func TestPathQueueOverflow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, tree := pausedDiscoveryFixture()
		defer close(tree.release)
		socket := &stalledReconnect{f.ws, make(chan struct{}), make(chan struct{})}
		defer close(socket.release)
		f.d.ws = socket
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() { _ = f.d.eventLoop(ctx) }()
		sendPluginCommand(t, f.ws, testPathCommand("/saves/d2r"))
		waitForPausedRead(t, tree)
		for range maxPathCommands - 4 {
			sendPluginCommand(t, f.ws, testPathCommand("/saves/live"))
		}

		// A rescan on each side of an enrollment must keep its place.
		// Only the final duplicate can share the retry at capacity.
		rescan := &pb.Message{Payload: &pb.Message_RescanGame{RescanGame: &pb.RescanGame{GameId: f.game}}}
		sendPluginCommand(t, f.ws, rescan)
		sendPluginCommand(t, f.ws, enrollmentCommand("/saves/live"))
		sendPluginCommand(t, f.ws, rescan)
		sendPluginCommand(t, f.ws, rescan)
		synctest.Wait()
		if len(f.d.paths) != maxPathCommands || f.d.reconnecting.Load() {
			t.Fatal("rescans crossed an enrollment or triggered premature overflow")
		}
		sendPluginCommand(t, f.ws, enrollmentCommand("/saves/live"))
		synctest.Wait()
		if len(f.d.paths) != maxPathCommands || !f.d.reconnecting.Load() {
			t.Error("excess configuration did not trigger bounded recovery")
		}
	})
}

func TestBlockedDiscoveryReadinessAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, tree := pausedDiscoveryFixture()
		f.d.plugins = &fakePluginManager{manifests: map[string]pluginmgr.PluginInfo{
			"other": {DefaultPaths: map[string]string{runtime.GOOS: "/saves/d2r"}, FileExtensions: []string{".d2s"}},
		}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- f.d.Run(ctx) }()
		waitForPausedRead(t, tree)
		sendPluginCommand(t, f.ws, discoveryLinkCommand())
		sendPluginCommand(t, f.ws, enrollmentCommand("/saves/live"))
		synctest.Wait()
		result := f.ws.sentProto("configResult", 0).GetConfigResult().GetResults()[f.game]
		if !result.GetSuccess() || countEventType(f.ws, "pushSave") != 1 {
			t.Errorf("discovery stalled enrollment: %v", f.ws.sentEventTypes())
		}
		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		default:
			t.Error("discovery stalled shutdown")
		}
		close(tree.release)
		synctest.Wait()
		if countEventType(f.ws, "gamesDiscovered") != 0 {
			t.Error("discovery replied after shutdown")
		}
	})
}
