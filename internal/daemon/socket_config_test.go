package daemon

import (
	"context"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/wsconn"
)

// Let the transport reconnect with enrollment and pairing still buffered. A
// subsequent TestPath on the new socket is the FIFO completion barrier.
func TestRetiredSocketCannotEnroll(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	peers := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		select {
		case peers <- peer:
		case <-ctx.Done():
			_ = peer.CloseNow()
		}
	}))
	defer srv.Close()
	client := wsconn.New(
		"ws"+strings.TrimPrefix(srv.URL, "http"),
		"fixture",
		wsconn.WithReconnect(time.Millisecond, time.Millisecond),
	)
	client.Start(ctx)
	defer client.Close()
	send := func(messages ...*pb.Message) *websocket.Conn {
		t.Helper()
		select {
		case peer := <-peers:
			for _, msg := range messages {
				frame, err := proto.Marshal(msg)
				if err != nil {
					t.Fatal(err)
				}
				if err := peer.Write(ctx, websocket.MessageBinary, frame); err != nil {
					t.Fatal(err)
				}
			}
			return peer
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return nil
		}
	}
	old := send(
		&pb.Message{Payload: &pb.Message_ConfigUpdate{ConfigUpdate: &pb.ConfigUpdate{Games: map[string]*pb.GameConfig{
			"d2r": {Enabled: true, SavePath: "/saves/d2r", FileExtensions: []string{".d2s"}},
		}}}},
		&pb.Message{Payload: &pb.Message_RefreshLinkCodeResult{RefreshLinkCodeResult: &pb.RefreshLinkCodeResult{
			LinkCode: "123456", ExpiresAt: timestamppb.New(time.Now().Add(time.Hour)),
		}}},
		&pb.Message{Payload: &pb.Message_SourceLinked{SourceLinked: &pb.SourceLinked{}}},
	)
	if err := old.Close(websocket.StatusGoingAway, "switch"); err != nil {
		t.Fatal(err)
	}
	current := send(&pb.Message{Payload: &pb.Message_TestPath{TestPath: &pb.TestPath{GameId: "d2r", Path: "/missing"}}})
	defer current.CloseNow()
	// All three old commands and the new barrier arrived before dispatch.
	waitFor(t, func() bool { return len(client.Messages()) == 4 })
	f := newSyncFixture("d2r")
	d := f.d
	d.ws = client
	d.SetLinkCallbacks(LinkCallbacks{
		OnLinked:   func() { t.Error("retired socket confirmed linkage") },
		OnLinkCode: func(string, time.Time) { t.Error("retired socket published a pairing code") },
	})
	clear(d.cfg.Games)
	clear(d.watchedDirs)
	d.allowedSaveRoots = []string{"/saves"}
	d.cfg.SourceUUID = "current"
	d.configDir = t.TempDir()
	done := make(chan error, 1)
	go func() { done <- d.eventLoop(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for {
		_, data, err := current.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		msg, err := decodeProto(data)
		if err != nil {
			t.Fatal(err)
		}
		if msg.GetConfigResult() != nil || msg.GetPushSave() != nil || msg.GetScanStarted() != nil {
			t.Fatalf("retired command produced %s", protoTypeName(msg))
		}
		if msg.GetTestPathResult().GetPath() == "/missing" {
			break
		}
	}
	if len(d.Status().Games) != 0 || len(loadConfigCache(d.configDir, d.cfg.SourceUUID)) != 0 {
		t.Fatal("retired command enrolled game")
	}
}

type reconnectOnStat struct {
	*fakeFS
	socket *rotatingConnection
}

func (fsys reconnectOnStat) Stat(path string) (fs.FileInfo, error) {
	fsys.socket.generation = 2
	return fsys.fakeFS.Stat(path)
}

func TestConfigReconnectDuringResolution(t *testing.T) {
	f := newSyncFixture("d2r")
	d := f.d
	socket := &rotatingConnection{f.ws, 1}
	d.ws = socket
	d.fs = reconnectOnStat{f.fs, socket}
	d.configDir, d.cfg.SourceUUID = t.TempDir(), "source"
	d.allowedSaveRoots = []string{"/saves"}
	d.watchedDirs = map[string]map[string]bool{"/saves/keep": {"keep": true}}
	d.cfg.Games = map[string]GameConfig{"keep": {Enabled: true, SavePath: "/saves/keep"}}
	cmd, err := proto.Marshal(&pb.Message{Payload: &pb.Message_ConfigUpdate{ConfigUpdate: &pb.ConfigUpdate{
		Games: map[string]*pb.GameConfig{
			f.game: {Enabled: true, SavePath: "/saves/d2r", FileExtensions: []string{".d2s"}},
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	d.handleCommand(t.Context(), cmd)
	entries, err := os.ReadDir(d.configDir)
	if err != nil {
		t.Fatal(err)
	}
	if socket.Session() != 2 || !d.cfg.Games["keep"].Enabled || len(d.cfg.Games) != 1 || len(entries) != 0 ||
		len(d.watchedDirs) != 1 || !d.watchedDirs["/saves/keep"]["keep"] || len(f.fs.readDirCalls) != 0 ||
		f.fs.readFileCount != 0 || len(f.ws.sentEventTypes()) != 0 {
		t.Fatalf(
			"retired config changed enrollment: games=%v files=%v events=%v",
			d.cfg.Games,
			entries,
			f.ws.sentEventTypes(),
		)
	}
	d.handleCommand(t.Context(), cmd)
	cache := loadConfigCache(d.configDir, d.cfg.SourceUUID)
	if len(cache) != 1 || !cache[f.game].Enabled || countEventType(f.ws, "configResult") != 1 ||
		len(d.watchedDirs) != 1 || !d.watchedDirs["/saves/d2r"][f.game] {
		t.Fatal("current command failed to enroll and reply")
	}
	f.persist(t, 0, true)
}

// Direct test commands originate on the fixture's current session.
func (d *Daemon) handleCommand(ctx context.Context, data []byte) {
	d.handleFrame(ctx, wsconn.Frame{Session: d.socketSession(), Data: data})
}

func (d *Daemon) handleConfigUpdate(ctx context.Context, update *pb.ConfigUpdate) {
	d.dispatchCommand(ctx, d.socketSession(), &pb.Message{Payload: &pb.Message_ConfigUpdate{ConfigUpdate: update}})
}

// Update one entry in a fixture using the same generation and invalidation
// rules as a full enrollment commit.
func (d *Daemon) storeGameCfg(gameID string, cfg GameConfig) {
	d.mu.RLock()
	next := maps.Clone(d.cfg.Games)
	generation := d.enrollmentGeneration
	d.mu.RUnlock()
	next[gameID] = cfg
	d.commitEnrollment(context.Background(), &pathCommand{
		session: d.socketSession(), generation: generation, next: next,
	})
}

func TestReplyAfterSocketReplacement(t *testing.T) {
	f := newSyncFixture("d2r")
	socket := &rotatingConnection{f.ws, 1}
	f.d.ws = socket
	f.d.fs = reconnectOnStat{f.fs, socket}
	f.d.allowedSaveRoots = []string{"/saves"}
	check := &pb.Message{Payload: &pb.Message_TestPath{TestPath: &pb.TestPath{GameId: f.game, Path: "/saves/d2r"}}}
	f.d.dispatchCommand(t.Context(), 1, check)
	if socket.Session() != 2 || len(f.ws.sentEventTypes()) != 0 {
		t.Fatal("path result escaped to the replacement socket")
	}
	f.d.dispatchCommand(t.Context(), 2, check)
	if !f.ws.sentProto("testPathResult", 0).GetTestPathResult().GetValid() {
		t.Fatal("fresh socket did not receive its path result")
	}
}

func TestRescanRetiredAfterDecode(t *testing.T) {
	f := newSyncFixture("d2r")
	socket := &rotatingConnection{f.ws, 1}
	f.d.ws = retiringPairingSocket{socket}
	msg := &pb.Message{Payload: &pb.Message_RescanGame{RescanGame: &pb.RescanGame{GameId: f.game}}}
	f.d.dispatchCommand(t.Context(), 1, msg)
	if socket.generation != 2 || f.fs.readFileCount != 0 || len(f.ws.sentEventTypes()) != 0 {
		t.Fatal("retired rescan adopted the new socket")
	}
	f.d.dispatchCommand(t.Context(), 2, msg)
	f.persist(t, 0, true)
}

// Native cleanup runs after publishing watch ownership and before reporting it.
type onWatchRemoval struct {
	Watcher
	run func()
}

func (w onWatchRemoval) Remove(path string) error {
	w.run()
	return w.Watcher.Remove(path)
}

func TestQueuedScanRetiredAfterCoverage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("d2r")
		d := f.d
		socket := &rotatingConnection{f.ws, 1}
		d.ws = socket
		d.allowedSaveRoots = []string{"/saves"}
		const root = "/saves/d2r"
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		d.watcher = onWatchRemoval{&failingWatcher{newFakeWatcher(), map[string]bool{root: true}}, func() {
			socket.generation++
			d.handleConfigUpdate(ctx, &pb.ConfigUpdate{Games: map[string]*pb.GameConfig{
				f.game: {Enabled: false, SavePath: root},
			}})
		}}
		d.startSweeps(ctx)
		d.scanGame(ctx, f.game, d.cfg.Games[f.game], false)
		synctest.Wait()
		events := f.ws.sentEventTypes()
		result := f.ws.sentProto("configResult", 0).GetConfigResult().GetResults()[f.game]
		if socket.generation != 2 || d.cfg.Games[f.game].Enabled || !result.GetSuccess() ||
			!slices.Equal(events, []string{"scanStarted", "configResult"}) {
			t.Fatalf("expected only the new disable result after reconnect, got %v, first result %v", events, result)
		}
	})
}
