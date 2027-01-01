package daemon

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/wsconn"
)

func ackBytes(t *testing.T, p *pb.PushSave) []byte {
	t.Helper()
	if p == nil || p.GetPushId() == "" || !p.GetSectionNamesComplete() {
		t.Fatalf("missing complete push with ID: %v", p)
	}
	b, err := proto.Marshal(&pb.Message{Payload: &pb.Message_PushSaveResult{PushSaveResult: &pb.PushSaveResult{
		GameId: p.GameId, PushId: p.PushId, SaveUuid: "fixture-save", SnapshotTimestamp: p.ParsedAt,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func ackPush(t *testing.T, d *Daemon, ws *fakeWSClient, index int) {
	t.Helper()
	d.handleCommand(t.Context(), ackBytes(t, ws.sentProto("pushSave", index).GetPushSave()))
}

// syncFixture drives the same watcher, scan and wire paths for files and
// directory units. The server can persist a write independently of its ACK.
type syncFixture struct {
	d                  *Daemon
	fs                 *fakeFS
	ws                 *fakeWSClient
	runner             *fakeRunner
	game, path, member string
	now                time.Time
	stored             map[string]*pb.GameSection
	summary, display   string
}

func newSyncFixture(game string) *syncFixture {
	f := &syncFixture{
		fs:     d2rFS(),
		ws:     newFakeWSClient(),
		runner: d2rRunner(),
		game:   game,
		path:   filepath.FromSlash("/saves/d2r/Hammerdin.d2s"),
		now:    time.Unix(1700000000, 123456789),
		stored: map[string]*pb.GameSection{},
	}
	f.ws.isConnected = true
	cfg, plugins := d2rConfig(), &fakePluginManager{}
	f.member = f.path
	root := filepath.Dir(f.path)
	if game == "palworld" {
		cfg, plugins, f.fs = palworldConfig(), palworldPluginManager(), palworldFS()
		f.path = filepath.FromSlash(palworldSaveDir)
		root = f.path
		f.member = filepath.Join(f.path, "Level.sav")
	}
	// The fake filesystem compares keys literally. Watcher events and
	// inventory walks must refer to the same native paths on Windows.
	gameCfg := cfg.Games[game]
	gameCfg.SavePath = filepath.FromSlash(gameCfg.SavePath)
	cfg.Games[game] = gameCfg
	nativeFixturePaths(f.fs.dirs)
	nativeFixturePaths(f.fs.files)
	f.d = New(cfg, f.fs, newFakeWatcher(), f.runner, f.ws, plugins, nil, testLogger())
	f.d.allowedSaveRoots = []string{"/saves"}
	f.d.configDir = ""
	f.d.watchedDirs[root] = map[string]bool{game: true}
	f.d.hasAnnounced = true
	f.d.now = func() time.Time { return f.now }
	f.edit("A")
	return f
}

func nativeFixturePaths[T any](entries map[string]T) {
	for path, entry := range entries {
		if native := filepath.FromSlash(path); native != path {
			entries[native] = entry
			delete(entries, path)
		}
	}
}

func (f *syncFixture) key() gamePath { return gamePath{f.game, f.path} }

func (f *syncFixture) edit(value string) {
	f.fs.files[f.member] = []byte(value)
	f.runner.results[f.game] = &GameState{Identity: Identity{GameID: f.game, SaveName: "Hero"},
		Summary: "fixture", Sections: map[string]Section{
			"overview":  {Data: jsontext.Value(fmt.Sprintf(`{"value":%q}`, value))},
			"inventory": {Data: jsontext.Value(`{"count":1}`)},
		}}
}

func (f *syncFixture) event(t *testing.T) {
	t.Helper()
	f.d.handleFileEvent(t.Context(), FileEvent{Path: f.path, Op: FileModify})
}

func (f *syncFixture) tick(t *testing.T, delta time.Duration) {
	t.Helper()
	f.now = f.now.Add(delta)
	f.d.retrySaves(t.Context())
}

func (f *syncFixture) push(t *testing.T, index int) *pb.PushSave {
	t.Helper()
	p := f.ws.sentProto("pushSave", index).GetPushSave()
	if p == nil || p.GetPushId() == "" || !p.GetSectionNamesComplete() {
		t.Fatalf("push %d missing or incomplete: %v (events %v)", index, p, f.ws.sentEventTypes())
	}
	return p
}

func (f *syncFixture) persist(t *testing.T, index int, ack bool) *pb.PushSave {
	t.Helper()
	p := f.push(t, index)
	for _, s := range p.Sections {
		f.stored[s.Name] = s
	}
	for name := range f.stored {
		if !slices.Contains(p.AllSectionNames, name) {
			delete(f.stored, name)
		}
	}
	for _, name := range p.AllSectionNames {
		if f.stored[name] == nil {
			t.Fatalf("missing %s after push %v", name, p)
		}
	}
	f.summary, f.display = p.Summary, p.Identity.DisplayName
	if ack {
		f.d.handleCommand(t.Context(), ackBytes(t, p))
	}
	return p
}

func (f *syncFixture) checkSettled(t *testing.T, value string) {
	t.Helper()
	if got := f.stored["overview"].GetData().GetFields()["value"].GetStringValue(); got != value {
		t.Fatalf("persisted value %q, want %q", got, value)
	}
	if len(f.d.attempts) != 0 || len(f.d.pending) != 0 || f.d.lastPushedSectionHashes[f.key()] == nil {
		t.Fatal("delivery did not settle")
	}
	pushes, runs := countEventType(f.ws, "pushSave"), len(f.runner.calls)
	f.tick(t, time.Hour)
	f.d.announceOnline(t.Context())
	if f.d.sessionLinked {
		f.d.handleSourceLinked(t.Context(), f.d.sessionUser)
	}
	f.event(t)
	if countEventType(f.ws, "pushSave") != pushes || len(f.runner.calls) != runs {
		t.Fatal("settled save ran or uploaded again")
	}
}

func bothUnits(t *testing.T, test func(*testing.T, *syncFixture)) {
	t.Helper()
	for _, game := range []string{"d2r", "palworld"} {
		t.Run(game, func(t *testing.T) { test(t, newSyncFixture(game)) })
	}
}

func TestDisconnectedParseReplaysOnReconnect(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		// Reproduce the original live D2R parse with the real disconnected
		// transport. No server or dial is needed to exercise Send.
		f.d.ws = wsconn.New("ws://example.invalid", "")
		f.event(t)
		if len(f.runner.calls) != 1 || f.d.lastPushedSectionHashes[f.key()] != nil || len(f.d.attempts) != 0 {
			t.Fatal("offline parse was suppressed or advanced the baseline")
		}
		f.d.ws = f.ws
		f.d.announceOnline(t.Context())
		f.persist(t, 0, true)
		f.checkSettled(t, "A")

		f.ws.isConnected = false
		f.ws.sendErr = wsconn.ErrDisconnected
		for _, v := range []string{"B", "C", "D"} {
			f.edit(v)
			f.event(t)
		}
		f.tick(t, time.Hour)
		f.ws.isConnected = true
		f.ws.sendErr = nil
		f.d.announceOnline(t.Context())
		if p := f.persist(t, 1, true); len(p.Sections) != 2 {
			t.Fatal("offline replay was partial")
		}
		f.checkSettled(t, "D")
	})
}

func TestCoalescedEditsAndLostReplies(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		f.event(t)
		f.persist(t, 0, true)
		f.edit("B")
		f.event(t)
		old := f.persist(t, 1, false)
		if len(old.Sections) != 2 {
			t.Fatal("expected full snapshot")
		}
		// The last edit reverts the committed delta. Diffing against the
		// acknowledged A here would incorrectly leave B on the server.
		for _, v := range []string{"C", "D", "A"} {
			f.edit(v)
			f.event(t)
		}
		if countEventType(f.ws, "pushSave") != 2 {
			t.Fatal("edit burst was not coalesced")
		}
		f.tick(t, time.Second)
		newest := f.persist(t, 2, false)
		if len(newest.Sections) != 2 || newest.GetPushId() == old.GetPushId() {
			t.Fatal("unsafe replay")
		}
		oldReply := ackBytes(t, old)
		newestReply := ackBytes(t, newest)
		f.d.handleCommand(t.Context(), oldReply)
		if len(f.d.pending) != 1 {
			t.Fatal("stale reply accepted")
		}
		f.d.handleCommand(t.Context(), newestReply)
		f.d.handleCommand(t.Context(), newestReply)
		f.d.handleCommand(t.Context(), oldReply)
		f.checkSettled(t, "A")

		f.edit("E")
		f.event(t)
		lost := f.persist(t, 3, false)
		f.tick(t, ackTimeout)
		f.tick(t, time.Second)
		replay := f.persist(t, 4, true)
		if replay.GetPushId() == lost.GetPushId() || len(replay.Sections) != 2 {
			t.Fatal("timeout did not replay full snapshot")
		}
		f.checkSettled(t, "E")
	})
}

func TestWriteFailureAndBoundedRetries(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		f.event(t)
		f.persist(t, 0, true)
		f.edit("B")
		f.ws.sendErr = errors.New("ambiguous write")
		f.event(t)
		f.ws.sendErr = nil
		f.tick(t, time.Millisecond)
		if countEventType(f.ws, "pushSave") != 1 {
			t.Fatal("retry without backoff")
		}
		f.tick(t, time.Second)
		if p := f.push(t, 1); len(p.Sections) != 2 {
			t.Fatal("write failure reused a delta")
		}
		for i := 1; i <= maxRetries; i++ {
			p := f.push(t, i)
			f.d.handlePushSaveResult(
				t.Context(),
				&pb.PushSaveResult{GameId: f.game, PushId: p.PushId, Error: pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE},
			)
			f.tick(t, time.Hour)
		}
		if countEventType(f.ws, "pushSave") != maxRetries+1 {
			t.Fatal("unbounded retry")
		}
		f.d.announceOnline(t.Context())
		f.persist(t, maxRetries+1, true)
		f.checkSettled(t, "B")
	})
}

func TestPermanentRejections(t *testing.T) {
	for _, reason := range []pb.PushSaveError{
		pb.PushSaveError_PUSH_SAVE_ERROR_CONFLICT,
		pb.PushSaveError_PUSH_SAVE_ERROR_INVALID_INPUT, pb.PushSaveError_PUSH_SAVE_ERROR_TOO_LARGE,
		pb.PushSaveError_PUSH_SAVE_ERROR_TOO_MANY_SECTIONS, pb.PushSaveError_PUSH_SAVE_ERROR_SAVE_REMOVED,
	} {
		t.Run(reason.String(), func(t *testing.T) {
			bothUnits(t, func(t *testing.T, f *syncFixture) {
				t.Helper()
				f.event(t)
				p := f.push(t, 0)
				f.d.handlePushSaveResult(
					t.Context(),
					&pb.PushSaveResult{GameId: f.game, PushId: p.PushId, Error: reason},
				)
				ackPush(t, f.d, f.ws, 0)
				f.tick(t, time.Hour)
				f.d.announceOnline(t.Context())
				f.event(t)
				if countEventType(f.ws, "pushSave") != 1 || len(f.d.lastPushedSectionHashes) != 0 {
					t.Fatal("rejection acknowledged or retried")
				}
				if reason == pb.PushSaveError_PUSH_SAVE_ERROR_CONFLICT {
					const want = "Upload failed — save conflict, check cloud progress before saving again"
					if title := f.d.DeliveryTitle(); title != want {
						t.Fatalf("conflict status: %q", title)
					}
				}
				f.edit("B")
				f.event(t)
				if reason == pb.PushSaveError_PUSH_SAVE_ERROR_SAVE_REMOVED {
					f.d.announceOnline(t.Context())
					if countEventType(f.ws, "pushSave") != 1 {
						t.Fatal("removed save resurrected")
					}
					return
				}
				f.persist(t, 1, true)
				f.checkSettled(t, "B")
			})
		})
	}
}

func TestColdRecoveryAndInvalidation(t *testing.T) {
	for _, action := range []string{"remove", "reload", "reconnect", "restart", "rescan", "identity"} {
		t.Run(action, func(t *testing.T) {
			bothUnits(t, func(t *testing.T, f *syncFixture) {
				t.Helper()
				f.event(t)
				stale := f.persist(t, 0, false)
				switch action {
				case "remove":
					f.d.handleFileEvent(t.Context(), FileEvent{Path: f.path, Op: FileRemove})
					f.event(t)
				case "reload":
					f.d.handlePluginReload(t.Context(), f.game)
				case "reconnect":
					f.d.announceOnline(t.Context())
				case "rescan":
					wire, err := proto.Marshal(
						&pb.Message{Payload: &pb.Message_RescanGame{RescanGame: &pb.RescanGame{GameId: f.game}}},
					)
					if err != nil {
						t.Fatal(err)
					}
					f.d.handleCommand(t.Context(), wire)
				case "restart":
					f.d = New(f.d.cfg, f.fs, newFakeWatcher(), f.runner, f.ws, f.d.plugins, nil, testLogger())
					f.d.allowedSaveRoots = []string{"/saves"}
					f.d.announceOnline(t.Context())
				case "identity":
					f.fs.files[f.member] = []byte("new player")
					f.runner.results[f.game].Identity.SaveName = "New Hero"
					f.event(t)
					f.tick(t, time.Second)
				}
				ackPush(t, f.d, f.ws, 0)
				f.d.handlePushSaveResult(
					t.Context(),
					&pb.PushSaveResult{
						GameId: f.game,
						PushId: stale.PushId,
						Error:  pb.PushSaveError_PUSH_SAVE_ERROR_GAME_REMOVED,
					},
				)
				if len(f.d.lastPushedSectionHashes) != 0 || len(f.d.pending) != 1 {
					t.Fatal("retired attempt affected current state")
				}
				p := f.persist(t, 1, false)
				if action == "identity" && (stale.Identity.Name != "Hero" || p.Identity.Name != "New Hero") {
					t.Fatalf("replacement identity %q -> %q", stale.Identity.Name, p.Identity.Name)
				}
				f.d.handleCommand(t.Context(), ackBytes(t, p))
				if len(p.Sections) != 2 || p.GetPushId() == stale.GetPushId() {
					t.Fatal("missing fresh complete push")
				}
				switch action {
				case "reload", "remove":
					if p.ParsedAt.AsTime().UnixMilli() <= stale.ParsedAt.AsTime().UnixMilli() {
						t.Fatal("invalidation reused the retired revision")
					}
				case "reconnect", "rescan":
					if !proto.Equal(p.ParsedAt, stale.ParsedAt) {
						t.Fatal("replay advanced an uncertain revision")
					}
				}
				f.checkSettled(t, "A")
			})
		})
	}
}

func legacyResult(p *pb.PushSave) *pb.PushSaveResult {
	return &pb.PushSaveResult{GameId: p.GameId, SaveUuid: "legacy-save",
		SnapshotTimestamp: timestamppb.New(p.ParsedAt.AsTime().Truncate(time.Millisecond))}
}

func TestLegacyACKCannotSettleEvenAtMatchingMillisecond(t *testing.T) {
	f := newSyncFixture("d2r")
	f.event(t)
	first := f.push(t, 0)
	for _, bad := range []*pb.PushSaveResult{
		{}, {GameId: f.game, SaveUuid: "legacy-save"},
		{GameId: f.game, SnapshotTimestamp: first.ParsedAt},
		{GameId: "other", SaveUuid: "legacy-save", SnapshotTimestamp: first.ParsedAt},
		{GameId: f.game, SaveUuid: "legacy-save", SnapshotTimestamp: timestamppb.New(f.now.Add(time.Millisecond))},
		{GameId: f.game, SaveUuid: "legacy-save", SnapshotTimestamp: first.ParsedAt, PushId: proto.String("unknown")},
		{GameId: f.game, SaveUuid: "legacy-save", SnapshotTimestamp: first.ParsedAt, PushId: proto.String("")},
		{GameId: "other", SaveUuid: "legacy-save", PushId: first.PushId},
	} {
		f.d.handlePushSaveResult(t.Context(), bad)
		if len(f.d.attempts) != 1 || len(f.d.lastPushedSectionHashes) != 0 {
			t.Fatalf("accepted %v", bad)
		}
	}
	f.d.handlePushSaveResult(t.Context(), legacyResult(first))
	if len(f.d.lastPushedSectionHashes) != 0 {
		t.Fatal("legacy receipt advanced baseline")
	}
	ackPush(t, f.d, f.ws, 0)

	f.tick(t, time.Millisecond)
	f.edit("B")
	f.event(t)
	a := f.push(t, 1)
	f.runner.results[f.game].Identity.SaveName = "Other"
	f.d.parseAndPush(t.Context(), f.game, "/saves/d2r/other.d2s", "other.d2s", []byte("other"), true)
	b := f.push(t, 2)
	if a.GetPushId() == b.GetPushId() || !proto.Equal(a.ParsedAt, b.ParsedAt) {
		t.Fatal("same-time attempts not uniquely correlated")
	}
	f.d.handlePushSaveResult(t.Context(), legacyResult(a))
	if len(f.d.attempts) != 2 {
		t.Fatal("ambiguous legacy acknowledgement accepted")
	}
	ackPush(t, f.d, f.ws, 2)
	f.d.handlePushSaveResult(t.Context(), legacyResult(b))
	if len(f.d.attempts) != 1 {
		t.Fatal("duplicate legacy reply matched remaining attempt")
	}
	ackPush(t, f.d, f.ws, 1)
	if len(f.d.attempts) != 0 || len(f.d.lastPushedSectionHashes) != 2 {
		t.Fatal("out-of-order ID replies not correlated")
	}
}

func TestMembershipAndMetadataDeltas(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		f.event(t)
		f.persist(t, 0, true)
		state := f.runner.results[f.game]
		delete(state.Sections, "inventory")
		for i := 1; i <= 3; i++ {
			if i == 2 {
				state.Summary = "changed"
			}
			if i == 3 {
				state.Identity.DisplayName = "display"
			}
			f.fs.files[f.member] = []byte{byte(i)}
			f.tick(t, time.Millisecond)
			f.event(t)
			p := f.persist(t, i, true)
			if len(p.Sections) != 1 || !slices.Equal(p.AllSectionNames, []string{"overview"}) ||
				f.stored["inventory"] != nil || f.summary != state.Summary || f.display != state.Identity.DisplayName {
				t.Fatalf("delta %d: %v", i, p)
			}
		}
		f.checkSettled(t, "A")
		f.fs.files[f.member] = []byte("empty")
		delete(state.Sections, "overview")
		f.tick(t, time.Millisecond)
		f.event(t)
		empty := f.push(t, 4)
		if len(empty.Sections) != 0 || len(empty.AllSectionNames) != 0 {
			t.Fatal("unexpected section in empty snapshot")
		}
		f.d.handlePushSaveResult(t.Context(), legacyResult(empty))
		f.tick(t, time.Hour)
		if len(f.d.pending) != 1 || countEventType(f.ws, "pushSave") != 5 {
			t.Fatal("legacy empty response acknowledged or spinning")
		}
		f.d.announceOnline(t.Context())
		f.persist(t, 5, true)
		f.d.announceOnline(t.Context())
		if len(f.stored) != 0 || len(f.d.pending) != 0 || countEventType(f.ws, "pushSave") != 6 {
			t.Fatal("explicit empty did not settle")
		}
	})
}

func TestMissingUUIDAndGuestFailureRecovery(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		f.runner.errors = map[string]error{f.game: errors.New("bad fixture")}
		f.event(t)
		f.event(t)
		if len(f.runner.calls) != 2 || countEventType(f.ws, "parseFailed") != 1 {
			t.Fatal("failed parse suppressed, or notification repeated")
		}
		delete(f.runner.errors, f.game)
		f.runner.results[f.game].Sections = nil
		f.event(t)
		if countEventType(f.ws, "pushSave") != 0 {
			t.Fatal("omitted sections treated as authoritative")
		}
		f.edit("A")
		f.event(t)
		p := f.push(t, 0)
		f.d.handlePushSaveResult(
			t.Context(),
			&pb.PushSaveResult{GameId: f.game, PushId: p.PushId, SnapshotTimestamp: p.ParsedAt},
		)
		if got := f.d.Status().Delivery; got != (DeliveryStatus{Retrying: 1}) || len(f.d.attempts) != 0 ||
			len(f.d.lastPushedSectionHashes) != 0 {
			t.Fatalf("empty UUID: %+v", got)
		}
		f.tick(t, time.Second)
		if retry := f.persist(t, 1, true); retry.GetPushId() == p.GetPushId() {
			t.Fatal("empty UUID retry reused retired push ID")
		}
		f.checkSettled(t, "A")
	})
}

func TestDirectoryUnitRequiresAllMembers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("palworld")
		f.fs.readErrs = map[string]error{f.member: errors.New("busy")}
		f.event(t)
		delete(f.fs.readErrs, f.member)
		if len(f.runner.calls) != 0 {
			t.Fatal("incomplete archive reached guest")
		}
		checkArchive := func(index int, want ...string) {
			t.Helper()
			if got := len(f.runner.calls); got != index+1 {
				t.Fatalf("parser calls = %d, want %d", got, index+1)
			}
			names, contents := readTarEntries(t, f.runner.calls[index].SaveBytes)
			if !slices.Equal(names, want) {
				t.Fatalf("guest received %v, want %v", names, want)
			}
			for _, name := range want {
				if contents[name] != string(f.fs.files[filepath.Join(f.path, name)]) {
					t.Fatalf("incorrect contents for %s", name)
				}
			}
			f.persist(t, index, true)
		}
		f.tick(t, time.Second)
		checkArchive(0, "Level.sav", "LevelMeta.sav", "Players/player1.sav")
		f.fs.dirs[filepath.Join(f.path, "Players")] = nil
		f.event(t)
		checkArchive(1, "Level.sav", "LevelMeta.sav")
		f.fs.dirs[filepath.Join(f.path, "Players")] = []string{"player2.sav"}
		f.fs.files[filepath.Join(f.path, "Players", "player2.sav")] = []byte("second player")
		f.event(t)
		checkArchive(2, "Level.sav", "LevelMeta.sav", "Players/player2.sav")
		f.checkSettled(t, "A")
	})
}

func TestFileRemoveDuringParse(t *testing.T) {
	f := newSyncFixture("d2r")
	runner := &blockingRunner{started: make(chan struct{}), release: make(chan struct{}), state: newD2RState()}
	f.d.runner = runner
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.d.handleFileEvent(t.Context(), FileEvent{Path: f.path, Op: FileModify})
	}()
	func() {
		defer close(runner.release)
		select {
		case <-runner.started:
			f.d.handleFileEvent(t.Context(), FileEvent{Path: f.path, Op: FileRemove})
		case <-done:
			t.Fatal("modify returned without parsing")
		case <-time.After(3 * time.Second):
			t.Fatal("parse did not start")
		}
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("parse did not finish")
	}
	if len(f.d.pending) != 0 || len(f.d.lastKnownSaveNames) != 0 || countEventType(f.ws, "pushSave") != 0 {
		t.Fatal("removed path resurrected")
	}
}

// libraryRunner counts calls across the guest boundary. Every execution
// emits progress, so an unchanged quiet scan cannot hide a run in the count.
type libraryRunner struct{ runs int }

func (r *libraryRunner) Run(
	_ context.Context,
	game, name string,
	data []byte,
	status func(string),
) (*GameState, error) {
	r.runs++
	status("reading fixture")
	return &GameState{Identity: Identity{GameID: game, SaveName: name}, Summary: string(data),
		Sections: map[string]Section{"overview": {Data: jsontext.Value(`{"present":true}`)}}}, nil
}

func TestQuietLibraryUncertainMetadata(t *testing.T) {
	fsys := &fakeFS{}
	measureQuietLibrary(t, fsys, fsys, nil)
}

func measureQuietLibrary(t *testing.T, fsys FS, files *fakeFS, markChanged func(string)) {
	t.Helper()
	const saves = 128
	const dir = "/saves/d2r"
	files.files = map[string][]byte{}
	files.dirs = map[string][]string{}
	for i := range saves {
		name := fmt.Sprintf("save-%03d.d2s", i)
		files.files[dir+"/"+name] = []byte("A")
		files.dirs[dir] = append(files.dirs[dir], name)
	}
	runner := &libraryRunner{}
	ws := newFakeWSClient()
	d := New(d2rConfig(), fsys, newFakeWatcher(), runner, ws, &fakePluginManager{}, nil, testLogger())
	d.hasAnnounced = true
	d.watchedDirs[dir] = map[string]bool{"d2r": true}
	// Simulate a slow library without adding wall-clock sleeps to the suite.
	now := time.Unix(1700000000, 0)
	d.now = func() time.Time { now = now.Add(time.Second); return now }
	measure := func(phase string, reads, runs int) {
		t.Helper()
		files.readFileCount = 0
		runner.runs = 0
		ws.sent = nil
		d.announceOnline(t.Context())
		var pushes, statuses, heartbeats int
		for _, wire := range ws.sent {
			msg, err := decodeProto(wire)
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case msg.GetSourceHeartbeat() != nil:
				heartbeats++
			case msg.GetPluginStatus() != nil:
				statuses++
			case msg.GetPushSave() != nil:
				pushes++
				p := msg.GetPushSave()
				if runs == 1 && (p.FileName != "save-063.d2s" || p.Summary != "B") {
					t.Fatalf("wrong edit %v", p)
				}
				d.handleCommand(t.Context(), ackBytes(t, p))
			}
		}
		t.Logf("%s, %d saves: reads=%d guest runs=%d statuses=%d pushes=%d simulated heartbeats=%d",
			phase, saves, files.readFileCount, runner.runs, statuses, pushes, heartbeats)
		if files.readFileCount != reads || runner.runs != runs || pushes != runs || statuses != 0 || heartbeats == 0 {
			t.Fatal("unexpected quiet scan work")
		}
	}
	measure("unknown baseline", saves, saves)
	unchangedReads, changedReads := saves, saves
	if markChanged != nil {
		unchangedReads, changedReads = 0, 1
	}
	measure("acknowledged", unchangedReads, 0)
	changed := dir + "/save-063.d2s"
	files.files[changed] = []byte("B")
	if markChanged != nil {
		markChanged(changed)
	}
	measure("same-size edit", changedReads, 1)
	measure("acknowledged again", unchangedReads, 0)
}

func TestExcludedSaveInvalidatesOutstandingAttempt(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		f.event(t)
		cfg := f.d.cfg.Games[f.game]
		cfg.ExcludeSaves = []string{filepath.Base(f.path)}
		f.d.storeGameCfg(f.game, cfg)
		ackPush(t, f.d, f.ws, 0)
		f.tick(t, time.Hour)
		f.d.announceOnline(t.Context())
		if len(f.d.pending) != 0 || len(f.d.lastPushedSectionHashes) != 0 || countEventType(f.ws, "pushSave") != 1 {
			t.Fatal("excluded save retained")
		}
		cfg.ExcludeSaves = nil
		f.d.storeGameCfg(f.game, cfg)
		f.d.announceOnline(t.Context())
		f.persist(t, 1, true)
		f.checkSettled(t, "A")
	})
}

func TestUnwatchMissingDirectoryCancelsRetries(t *testing.T) {
	f := newSyncFixture("palworld")
	f.event(t)
	delete(f.fs.dirs, f.path)
	f.d.unwatchGame(t.Context(), f.game)
	ackPush(t, f.d, f.ws, 0)
	if len(f.d.watchedDirs) != 0 || len(f.d.pending) != 0 || len(f.d.lastPushedSectionHashes) != 0 {
		t.Fatal("vanished glob match retained delivery state")
	}
}

// Model an old decoder discarding fields added after PushSave.file_name.
// The fixture only knows the original field numbers, not the generated
// representation or ordering of the new fields.
func TestLegacyPushWire(t *testing.T) {
	f := newSyncFixture("d2r")
	f.event(t)
	push := f.push(t, 0)
	wire, err := proto.Marshal(push)
	if err != nil {
		t.Fatal(err)
	}
	var old []byte
	for len(wire) > 0 {
		field, _, size := protowire.ConsumeField(wire)
		if size < 0 {
			t.Fatal(protowire.ParseError(size))
		}
		if field <= 7 {
			old = append(old, wire[:size]...)
		}
		wire = wire[size:]
	}
	var decoded pb.PushSave
	if err := proto.Unmarshal(old, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.PushId != nil || decoded.SectionNamesComplete != nil ||
		!slices.Equal(decoded.AllSectionNames, []string{"inventory", "overview"}) || len(decoded.Sections) != 2 {
		t.Fatalf("legacy wire lost membership: %v", &decoded)
	}
	reply, err := proto.Marshal(&pb.Message{Payload: &pb.Message_PushSaveResult{
		PushSaveResult: legacyResult(&decoded),
	}})
	if err != nil {
		t.Fatal(err)
	}
	f.d.handleCommand(t.Context(), reply)
	if len(f.d.pending) != 1 || f.d.lastPushedSectionHashes[f.key()] != nil {
		t.Fatal("legacy response confirmed storage")
	}
}

// Enforce receiver limits locally without truncating a valid snapshot.
func TestPushBoundaryPayloads(t *testing.T) {
	for _, tc := range []struct {
		name        string
		count, size int
		outcome     pb.PushSaveError
	}{
		{"sections", 256, 0, pb.PushSaveError_PUSH_SAVE_ERROR_UNSPECIFIED},
		{"extra section", 257, 0, pb.PushSaveError_PUSH_SAVE_ERROR_TOO_MANY_SECTIONS},
		{"bytes", 1, 1 << 20, pb.PushSaveError_PUSH_SAVE_ERROR_UNSPECIFIED},
		{"extra byte", 1, 1<<20 + 1, pb.PushSaveError_PUSH_SAVE_ERROR_TOO_LARGE},
		{"split Unicode", 2, 1 << 20, pb.PushSaveError_PUSH_SAVE_ERROR_UNSPECIFIED},
		{"split Unicode extra byte", 2, 1<<20 + 1, pb.PushSaveError_PUSH_SAVE_ERROR_TOO_LARGE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSyncFixture("d2r")
			sections := map[string]Section{}
			if tc.count == 2 {
				sections = splitUnicodeSections(tc.size)
			} else {
				for i := range tc.count {
					data := "{}"
					if tc.size > 0 {
						data = `{"v":"` + strings.Repeat("a", tc.size-len(`{"v":""}`)) + `"}`
					}
					sections[fmt.Sprintf("section-%03d", i)] = Section{Data: jsontext.Value(data)}
				}
			}
			f.runner.results[f.game].Sections = sections
			f.event(t)
			if tc.outcome != pb.PushSaveError_PUSH_SAVE_ERROR_UNSPECIFIED {
				if countEventType(f.ws, "pushSave") != 0 || f.d.Status().Delivery.Failed != 1 ||
					f.d.lastPushedSectionHashes[f.key()] != nil {
					t.Fatal("oversize snapshot must fail before writing")
				}
				return
			}
			push := f.push(t, 0)
			checkSnapshotSections(t, push, sections)
			if tc.size > 0 && tc.count == 1 {
				payload, err := push.Sections[0].Data.MarshalJSON()
				if err != nil || len(payload) != tc.size {
					t.Fatalf("payload bytes %d, want %d, err %v", len(payload), tc.size, err)
				}
			}
			f.d.handleCommand(t.Context(), ackBytes(t, push))
			if len(f.d.pending) != 0 || f.d.lastPushedSectionHashes[f.key()] == nil {
				t.Fatal("ACK missing")
			}
		})
	}
}

func TestArchiveFailureDoesNotSeedDedup(t *testing.T) {
	f := newSyncFixture("palworld")
	// Synthetic path that cannot be encoded in a tar header.
	const invalid = "invalid\x00.sav"
	f.fs.files[filepath.Join(f.path, invalid)] = []byte("data")
	for range 2 {
		f.d.dispatchDirectoryUnit(t.Context(), fileJob{game: f.game, path: f.path, quiet: true}, []string{invalid})
		if len(f.d.lastPushedSectionHashes) != 0 || len(f.runner.calls) != 0 {
			t.Fatal("failed archive reached parser or cache")
		}
	}
	if f.d.pending[f.key()].scan.parseRetries != 2 {
		t.Fatal("second archive attempt suppressed")
	}
	f.tick(t, time.Minute)
	f.persist(t, 0, true)
	f.checkSettled(t, "A")
}

func TestLostDeletionOnlyDeltaReplaysSurvivingSections(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		f.event(t)
		original := f.persist(t, 0, true)
		delete(f.runner.results[f.game].Sections, "inventory")
		f.fs.files[f.member] = []byte("inventory removed")
		f.event(t)
		// Drop this entire write. The store still contains the inventory.
		delta := f.push(t, 1)
		if len(delta.Sections) != 1 || !slices.Equal(delta.AllSectionNames, []string{"overview"}) {
			t.Fatalf("expected complete deletion snapshot: %v", delta)
		}
		f.d.announceOnline(t.Context())
		replay := f.persist(t, 2, true)
		if replay.Summary != original.Summary || len(replay.Sections) != 1 ||
			replay.Sections[0].Name != "overview" || f.stored["inventory"] != nil {
			t.Fatalf("replay did not reconcile inventory: %v", replay)
		}
		ackPush(t, f.d, f.ws, 1)
		f.checkSettled(t, "A")
	})
}

func TestSnapshotTimeOrdersEditsAndSurvivesRetry(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		f.event(t)
		first := f.persist(t, 0, true)
		f.edit("B")
		f.event(t)
		edit := f.push(t, 1)
		if edit.ParsedAt.AsTime().UnixMilli() <= first.ParsedAt.AsTime().UnixMilli() {
			t.Error("same-millisecond edit would be refused as stale")
		}
		f.tick(t, ackTimeout)
		f.tick(t, time.Second)
		retry := f.push(t, 2)
		f.now = f.now.Add(time.Hour)
		f.d.announceOnline(t.Context())
		replay := f.push(t, 3)
		for _, p := range []*pb.PushSave{retry, replay} {
			if !proto.Equal(p.ParsedAt, edit.ParsedAt) || p.GetPushId() == edit.GetPushId() || len(p.Sections) != 2 {
				t.Error("a replay must keep its original time, include every section and refresh its attempt ID")
			}
		}
		ackPush(t, f.d, f.ws, 1)
		ackPush(t, f.d, f.ws, 2)
		if len(f.d.pending) != 1 {
			t.Fatal("retired ACK acknowledged replay")
		}
		f.persist(t, 3, true)
		f.now = f.now.Add(-2 * time.Hour)
		f.edit("C")
		f.event(t)
		if f.push(t, 4).ParsedAt.AsTime().UnixMilli() <= edit.ParsedAt.AsTime().UnixMilli() {
			t.Fatal("clock rollback broke ordering")
		}
	})
}

func TestSnapshotTimeSurvivesBusyFile(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		f.event(t)
		first := f.push(t, 0)
		f.tick(t, ackTimeout)
		f.fs.readErrs = map[string]error{f.member: errors.New("busy")}
		f.tick(t, time.Second)
		delete(f.fs.readErrs, f.member)
		f.tick(t, time.Minute)
		replay := f.push(t, 1)
		if !proto.Equal(replay.ParsedAt, first.ParsedAt) || replay.GetPushId() == first.GetPushId() {
			t.Fatal("busy file made old bytes appear new")
		}
	})
}

func TestSnapshotTimeAfterRejectedReplay(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		f.event(t)
		first := f.push(t, 0)
		f.now = f.now.Add(-time.Hour)
		f.d.announceOnline(t.Context())
		replay := f.push(t, 1)
		if !proto.Equal(replay.ParsedAt, first.ParsedAt) || replay.GetPushId() == first.GetPushId() {
			t.Fatal("reconnect must replay the uncertain revision with a new attempt ID")
		}
		f.d.handlePushSaveResult(t.Context(), &pb.PushSaveResult{
			GameId: f.game, PushId: replay.PushId, Error: pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE,
		})
		// Backoff follows the local clock even when the revision is in the future.
		f.tick(t, time.Second)
		retry := f.push(t, 2)
		if !proto.Equal(retry.ParsedAt, first.ParsedAt) || replay.GetPushId() == retry.GetPushId() {
			t.Fatal("rejection must preserve the uncertain revision across clock rollback")
		}
		ackPush(t, f.d, f.ws, 1)
		if f.d.attempts[retry.GetPushId()] == nil {
			t.Fatal("retired receipt settled the new attempt")
		}
		f.persist(t, 2, true)
		f.checkSettled(t, "A")
	})
}
