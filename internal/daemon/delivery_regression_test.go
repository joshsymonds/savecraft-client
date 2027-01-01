package daemon

import (
	"bytes"
	"encoding/json/jsontext"
	"fmt"
	"io/fs"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

func TestDeliveryRotation(t *testing.T) {
	ws := newFakeWSClient()
	ws.isConnected = true
	runner := d2rRunner()
	d := New(d2rConfig(), d2rFS(), newFakeWatcher(), runner, ws, &fakePluginManager{}, nil, testLogger())
	for i, slot := range []string{"A", "B", "A"} {
		state := newD2RState()
		state.Sections = map[string]Section{
			"inventory": {Data: jsontext.Value(fmt.Sprintf(`{"value":%d}`, 1+i%2))},
			"turn":      {Data: jsontext.Value(fmt.Sprintf(`{"value":%d}`, i+1))},
		}
		runner.results["d2r"] = state
		d.parseAndPush(t.Context(), "d2r", "/saves/d2r/"+slot+".d2s", slot+".d2s", []byte{byte(i)}, true)
		if n := countEventType(ws, "pushSave"); n != i+1 {
			t.Fatalf("after turn %d got %d pushes, want %d", i+1, n, i+1)
		}
		push := ws.sentProto("pushSave", i).GetPushSave()
		if push.GetGameId() != "d2r" || push.GetIdentity().GetName() != "Hammerdin" {
			t.Fatalf("turn %d pushed %q/%q, want d2r/Hammerdin", i+1, push.GetGameId(), push.GetIdentity().GetName())
		}
		// Each complete snapshot replaces the previous contents of this save.
		checkSnapshotSections(t, push, state.Sections)
		confirmPush(t, d, push)
	}
}

func TestDeliveryLostACK(t *testing.T) {
	ws := newFakeWSClient()
	ws.isConnected = true
	runner := d2rRunner()
	d := New(d2rConfig(), d2rFS(), newFakeWatcher(), runner, ws, &fakePluginManager{}, nil, testLogger())
	d.announceOnline(t.Context())
	d.announceOnline(t.Context())
	if n := countEventType(ws, "pushSave"); n != 2 {
		t.Fatalf("lost ACK, got %d attempts across reconnect, want 2", n)
	}
	confirmDelivery(t, d, ws, 1)
	d.announceOnline(t.Context())
	if n := countEventType(ws, "pushSave"); n != 2 {
		t.Fatalf("confirmed snapshot retried, got %d attempts", n)
	}
}

func TestDeliveryMetadata(t *testing.T) {
	for name, edit := range map[string]func(*GameState){
		"summary": func(s *GameState) { s.Summary = "new summary" },
		"display": func(s *GameState) { s.Identity.DisplayName = "新" },
		"removal": func(s *GameState) { delete(s.Sections, "inventory") },
		"empty":   func(s *GameState) { clear(s.Sections) },
	} {
		t.Run(name, func(t *testing.T) {
			ws := newFakeWSClient()
			ws.isConnected = true
			runner := d2rRunner()
			d := New(d2rConfig(), d2rFS(), newFakeWatcher(), runner, ws, &fakePluginManager{}, nil, testLogger())
			state := newD2RState()
			state.Sections["inventory"] = Section{Data: jsontext.Value(`{}`)}
			runner.results["d2r"] = state
			d.parseAndPush(t.Context(), "d2r", "/saves/d2r/A.d2s", "A.d2s", []byte("one"), true)
			confirmDelivery(t, d, ws, 0)
			edit(state)
			runner.results["d2r"] = state
			d.parseAndPush(t.Context(), "d2r", "/saves/d2r/A.d2s", "A.d2s", []byte("two"), true)
			p := confirmDelivery(t, d, ws, 1)
			if p.Summary != state.Summary || p.Identity.DisplayName != state.Identity.DisplayName ||
				len(p.AllSectionNames) != len(state.Sections) {
				t.Fatalf("wrong snapshot %v", p)
			}
		})
	}
}

func TestDeliveryWarmReconnect(t *testing.T) {
	d, fsys, runner, ws := reconnectFixture(t)
	d.hasAnnounced = true
	d.announceOnline(t.Context())
	d.handleSourceLinked(t.Context(), "")
	if runner.calls != 0 {
		t.Fatalf("warm reconnect re-parsed %d saves", runner.calls)
	}
	fsys.files[filepath.FromSlash("/saves/d2r/save42.d2s")] = []byte("B")
	d.announceOnline(t.Context())
	d.handleSourceLinked(t.Context(), "")
	if runner.calls != 1 || countEventType(ws, "pushSave") != 1 {
		t.Fatalf("one edit ran %d parsers, pushed %d times", runner.calls, countEventType(ws, "pushSave"))
	}
	if got := confirmDelivery(t, d, ws, 0); got.Summary != "B" || got.FileName != "save42.d2s" {
		t.Fatal(got)
	}
}

func TestSessionUnlinkedWhileOffline(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		d := f.d
		d.hasAnnounced = false
		d.handleSourceLinked(t.Context(), "")
		d.announceOnline(t.Context())
		confirmDelivery(t, d, f.ws, 0)
		d.announceOnline(t.Context())
		d.handleRefreshLinkCodeResult(t.Context(), &pb.RefreshLinkCodeResult{
			LinkCode: "654321", ExpiresAt: timestamppb.New(time.Now().Add(time.Hour)),
		})
		if countEventType(f.ws, "pushSave") != 2 {
			t.Fatal("unlinked source inherited the prior account's confirmed snapshot")
		}
		confirmDelivery(t, d, f.ws, 1)
		d.handleSourceLinked(t.Context(), "")
		if countEventType(f.ws, "pushSave") != 3 {
			t.Fatal("new account inherited the unlinked snapshot")
		}
	})
}

type timedSlots struct {
	*fakeFS
	times map[string]time.Time
}
type slotInfo struct {
	fs.FileInfo
	modified time.Time
}

func (s slotInfo) ModTime() time.Time { return s.modified }
func (s timedSlots) Stat(path string) (fs.FileInfo, error) {
	info, err := s.fakeFS.Stat(path)
	if err != nil {
		return nil, err
	}
	return slotInfo{info, s.times[path]}, nil
}

func TestDeliveryOlderSlotCannotWinScan(t *testing.T) {
	const a = "/saves/d2r/A.d2s"
	const b = "/saves/d2r/B.d2s"
	ws := newFakeWSClient()
	ws.isConnected = true
	slots := timedSlots{d2rFS(), map[string]time.Time{a: time.Unix(2, 0), b: time.Unix(1, 0)}}
	slots.dirs["/saves/d2r"] = []string{"A.d2s", "B.d2s"}
	slots.files[a] = []byte("latest")
	slots.files[b] = []byte("older")
	d := New(
		d2rConfig(),
		slots,
		newFakeWatcher(),
		&slotRunner{shared: true},
		ws,
		&fakePluginManager{},
		nil,
		testLogger(),
	)
	d.announceOnline(t.Context())
	if got := confirmDelivery(t, d, ws, 0); got.Summary != "latest" {
		t.Fatal(got)
	}
	slots.dirs["/saves/d2r"] = []string{"B.d2s", "A.d2s"}
	d.announceOnline(t.Context())
	if n := countEventType(ws, "pushSave"); n != 1 {
		t.Fatalf("older slot replayed, %d pushes", n)
	}
	slots.files[b] = []byte("newest")
	slots.times[b] = time.Unix(3, 0)
	d.announceOnline(t.Context())
	if got := confirmDelivery(t, d, ws, 1); got.Summary != "newest" {
		t.Fatal(got)
	}
	d.handleFileEvent(t.Context(), FileEvent{Path: a, Op: FileModify})
	if countEventType(ws, "pushSave") != 2 {
		t.Fatal("late watcher event replayed older slot")
	}
}

func TestDeliveryRejectsMismatchedReceipts(t *testing.T) {
	f := newSyncFixture("d2r")
	f.event(t)
	p := f.push(t, 0)
	if p.ParsedAt.GetNanos()%1_000_000 != 0 {
		t.Fatal("expected millisecond precision")
	}
	receipt := func() *pb.PushSaveResult {
		return &pb.PushSaveResult{GameId: p.GameId, SaveUuid: "stored", PushId: p.PushId, SnapshotTimestamp: p.ParsedAt}
	}
	for name, edit := range map[string]func(*pb.PushSaveResult){
		"no ID":  func(r *pb.PushSaveResult) { r.PushId = nil },
		"old ID": func(r *pb.PushSaveResult) { r.PushId = proto.String("old") },
		"wrong revision": func(r *pb.PushSaveResult) {
			r.SnapshotTimestamp = timestamppb.New(r.SnapshotTimestamp.AsTime().Add(time.Millisecond))
		},
		"absent revision": func(r *pb.PushSaveResult) { r.SnapshotTimestamp = nil },
		"wrong game":      func(r *pb.PushSaveResult) { r.GameId = "wrong" },
	} {
		r := receipt()
		edit(r)
		f.d.handlePushSaveResult(t.Context(), r)
		if got := f.d.Status().Delivery; got != (DeliveryStatus{Pending: 1}) || f.d.attempts[p.GetPushId()] == nil ||
			len(f.d.lastPushedSectionHashes) != 0 {
			t.Fatalf("%s changed outstanding attempt: %+v", name, got)
		}
	}
	f.persist(t, 0, true)
	f.checkSettled(t, "A")
}

func TestDeliveryCanonicalGameAndSession(t *testing.T) {
	ws := newFakeWSClient()
	ws.isConnected = true
	cfg := d2rConfig()
	cfg.Games["mtga"] = cfg.Games["d2r"]
	delete(cfg.Games, "d2r")
	runner := &fakeRunner{results: map[string]*GameState{"mtga": newD2RState()}}
	runner.results["mtga"].Identity.GameID = "magic"
	d := New(cfg, d2rFS(), newFakeWatcher(), runner, ws, &fakePluginManager{}, nil, testLogger())
	d.announceOnline(t.Context())
	p := ws.sentProto("pushSave", 0).GetPushSave()
	if p.GetGameId() != "magic" {
		t.Fatalf("game ID %q", p.GetGameId())
	}
	confirmDelivery(t, d, ws, 0)
	if got := d.Status().Delivery; got != (DeliveryStatus{}) {
		t.Fatal(got)
	}
	d.handleSourceLinked(t.Context(), "")
	if n := countEventType(ws, "pushSave"); n != 2 {
		t.Fatalf("new account inherited cloud state, sends=%d", n)
	}
	confirmDelivery(t, d, ws, 0)
	if d.Status().Delivery.Pending != 1 {
		t.Fatal("previous session cleared new attempt")
	}
	confirmDelivery(t, d, ws, 1)
	if got := d.Status().Delivery; got != (DeliveryStatus{}) {
		t.Fatal(got)
	}
}

type rotatingConnection struct {
	*fakeWSClient
	generation uint64
}

func (c *rotatingConnection) Session() uint64 { return c.generation }

func TestDeliveryOldSocketResultBeforeConnectNotification(t *testing.T) {
	f := newSyncFixture("d2r")
	c := &rotatingConnection{f.ws, 1}
	f.d.ws = c
	f.event(t)
	c.generation++
	ackPush(t, f.d, f.ws, 0)
	if f.d.Status().Delivery.Pending != 1 {
		t.Fatal("queued reply from old socket advanced baseline")
	}
	f.d.announceOnline(t.Context())
	f.persist(t, 1, true)
	f.checkSettled(t, "A")
}

func TestDeliveryStatusTransitions(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		f.event(t)
		if f.d.DeliveryTitle() != "Uploads pending" {
			t.Fatal(f.d.Status())
		}
		f.tick(t, ackTimeout)
		if f.d.DeliveryTitle() != "Retrying uploads" {
			t.Fatal(f.d.Status())
		}
		f.tick(t, time.Second)
		p := f.push(t, 1)
		f.d.handlePushSaveResult(
			t.Context(),
			&pb.PushSaveResult{GameId: f.game, PushId: p.PushId, Error: pb.PushSaveError_PUSH_SAVE_ERROR_TOO_LARGE},
		)
		if f.d.Status().Delivery.Failed != 1 || f.d.DeliveryTitle() == "Connected" {
			t.Fatal(f.d.Status())
		}
		f.edit("B")
		f.event(t)
		f.persist(t, 2, true)
		if f.d.DeliveryTitle() != "Connected" {
			t.Fatal(f.d.Status())
		}
		f.ws.isConnected = false
		if f.d.DeliveryTitle() == "Connected" {
			t.Fatal("stale connection status")
		}
	})
}

func TestDeliveryOtherSourceReplacedUnchangedSection(t *testing.T) {
	first, second := newSyncFixture("d2r"), newSyncFixture("d2r")
	second.d.cfg.SourceID = "second"
	second.stored = first.stored
	first.event(t)
	first.persist(t, 0, true)
	second.edit("B")
	second.runner.results["d2r"].Sections["inventory"] = Section{Data: jsontext.Value(`{"count":2}`)}
	second.event(t)
	second.persist(t, 0, true)
	if got := first.stored["inventory"].Data.Fields["count"].GetNumberValue(); got != 2 {
		t.Fatalf("other device stored %v", got)
	}
	// An unreported edit still needs reconciliation with the other source.
	first.fs.files[first.path] = []byte("unreported edit")
	first.event(t)
	if first.d.Status().Delivery.Pending != 1 || first.d.lastPushedSectionHashes[first.key()] != nil {
		t.Fatal("edit confirmed before storage receipt")
	}
	first.persist(t, 1, true)
	first.checkSettled(t, "A")
	if got := first.stored["inventory"].Data.Fields["count"].GetNumberValue(); got != 1 {
		t.Fatalf("stale cross-device inventory %v", got)
	}
}

func TestDeliveryConflictGetsFreshAttempt(t *testing.T) {
	f := newSyncFixture("d2r")
	f.event(t)
	initial := f.push(t, 0)
	f.d.handlePushSaveResult(
		t.Context(),
		&pb.PushSaveResult{GameId: f.game, PushId: initial.PushId, Error: pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE},
	)
	f.tick(t, time.Second)
	replay := f.persist(t, 1, true)
	if initial.GetPushId() == replay.GetPushId() || !proto.Equal(initial.ParsedAt, replay.ParsedAt) {
		t.Fatal("retry must refresh the attempt ID and keep the original revision")
	}
	f.checkSettled(t, "A")
}

func TestSessionAccountChangesAcrossDisconnect(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		d := f.d
		link := func(id string) {
			data, err := proto.Marshal(&pb.Message{Payload: &pb.Message_SourceLinked{
				SourceLinked: &pb.SourceLinked{UserUuid: id},
			}})
			if err != nil {
				t.Fatal(err)
			}
			d.handleCommand(t.Context(), data)
		}
		d.hasAnnounced = false
		link("first")
		d.announceOnline(t.Context())
		old := ackBytes(t, f.persist(t, 0, true))
		d.announceOnline(t.Context())
		link("first")
		if len(f.runner.calls) != 1 {
			t.Fatal("same account lost confirmed snapshot")
		}
		f.edit("B")
		f.runner.results[f.game].Identity.SaveName = ""
		d.announceOnline(t.Context())
		if countEventType(f.ws, "pushSave") != 1 {
			t.Fatal("sent the previous account's player while confirmation was pending")
		}
		link("second")
		if countEventType(f.ws, "pushSave") != 1 {
			t.Fatal("reused the previous account's enrollment")
		}
		f.configureSaves(t)
		d.handleCommand(t.Context(), old)
		if d.Status().Delivery.Pending != 1 || len(d.lastPushedSectionHashes) != 0 {
			t.Fatal("different account inherited prior receipt")
		}
		clear(f.stored)
		if p := f.persist(t, 1, true); p.Identity.Name != unknownSaveName {
			t.Fatalf("inherited previous player %q", p.Identity.Name)
		}
		f.checkSettled(t, "B")
	})
}

func (f *syncFixture) reject(t *testing.T, push *pb.PushSave, reason pb.PushSaveError) {
	t.Helper()
	f.d.handlePushSaveResult(t.Context(), &pb.PushSaveResult{
		GameId: push.GameId, PushId: push.PushId, Error: reason,
	})
}

func TestDeliveryLostACKWithNewerSnapshot(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		f.event(t)
		original := f.persist(t, 0, false)

		other := newSyncFixture(f.game)
		other.d.cfg.SourceID = "second"
		other.stored = f.stored
		other.now = f.now.Add(time.Second)
		other.edit("B")
		other.event(t)
		newer := other.persist(t, 0, true)

		f.tick(t, ackTimeout)
		previous := original
		for i := 1; i <= maxRetries; i++ {
			f.tick(t, time.Second<<(i-1))
			replay := f.push(t, i)
			// A receiver would accept a later timestamp and overwrite B.
			if replay.ParsedAt.AsTime().After(newer.ParsedAt.AsTime()) {
				t.Fatalf("replay %d of A at %v would overwrite B at %v", i, replay.ParsedAt, newer.ParsedAt)
			}
			if !proto.Equal(replay.ParsedAt, original.ParsedAt) || replay.GetPushId() == previous.GetPushId() {
				t.Fatalf("wrong revision or attempt on replay %d", i)
			}
			f.reject(t, replay, pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE)
			previous = replay
		}
		f.tick(t, time.Hour)
		if countEventType(f.ws, "pushSave") != maxRetries+1 || f.d.Status().Delivery.Failed != 1 {
			t.Fatal("stale snapshot did not park after bounded retries")
		}
		f.d.announceOnline(t.Context())
		replay := f.push(t, maxRetries+1)
		if !proto.Equal(replay.ParsedAt, original.ParsedAt) {
			t.Fatal("reconnect advanced the stale revision")
		}
		f.reject(t, replay, pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE)
		f.edit("C")
		f.event(t)
		f.tick(t, time.Second)
		edit := f.persist(t, maxRetries+2, true)
		if !edit.ParsedAt.AsTime().After(newer.ParsedAt.AsTime()) || len(edit.Sections) != 2 {
			t.Fatal("genuine edit did not get a fresh complete snapshot")
		}
		f.checkSettled(t, "C")
	})
}

func (f *syncFixture) configureSaves(t *testing.T, excluded ...string) {
	t.Helper()
	f.d.allowedSaveRoots = testAllSaveRoots()
	cfg := f.d.cfg.Games[f.game]
	f.d.handleConfigUpdate(t.Context(), &pb.ConfigUpdate{Games: map[string]*pb.GameConfig{
		f.game: {
			Enabled: true, SavePath: cfg.SavePath, FileExtensions: cfg.FileExtensions,
			FilePatterns: cfg.FilePatterns, ExcludeDirs: cfg.ExcludeDirs, ExcludeSaves: excluded,
		},
	}})
}

func TestDeliveryRestoreWithUnchangedConfig(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		f.d.handleSourceLinked(t.Context(), "same-user")
		f.event(t)
		first := f.push(t, 0)
		f.reject(t, first, pb.PushSaveError_PUSH_SAVE_ERROR_SAVE_REMOVED)

		// ConfigUpdate is the only restore signal. If the receiver still
		// excludes this identity, one probe must park it again.
		f.configureSaves(t)
		probe := f.push(t, 1)
		if probe.GetPushId() == first.GetPushId() || len(probe.Sections) != 2 {
			t.Fatal("expected a fresh full upload on config refresh")
		}
		f.reject(t, probe, pb.PushSaveError_PUSH_SAVE_ERROR_SAVE_REMOVED)
		f.edit("B")
		f.event(t)
		f.tick(t, time.Hour)
		f.d.rescanEnrolled(t.Context(), f.d.socketSession(), f.game)
		f.d.announceOnline(t.Context())
		f.d.handleSourceLinked(t.Context(), "same-user")
		if countEventType(f.ws, "pushSave") != 2 || f.d.Status().Delivery.Failed != 1 {
			t.Fatal("server removal did not suppress edits and ordinary retries")
		}

		f.configureSaves(t)
		ackPush(t, f.d, f.ws, 1)
		f.configureSaves(t)
		if countEventType(f.ws, "pushSave") != 3 || f.d.Status().Delivery.Pending != 1 {
			t.Fatal("repeated config or stale receipt disturbed the restore attempt")
		}
		f.persist(t, 2, true)
		f.checkSettled(t, "B")
	})
}

func TestDeliveryRestoreKeepsOtherReceipts(t *testing.T) {
	f := newSyncFixture("d2r")
	f.d.runner = &slotRunner{}
	cfg := f.d.cfg.Games[f.game]
	for _, name := range []string{"a.d2s", "b.d2s", "c.d2s", "d.d2s"} {
		f.fs.dirs[cfg.SavePath] = append(f.fs.dirs[cfg.SavePath], name)
		f.fs.files[filepath.Join(cfg.SavePath, name)] = []byte(name)
	}
	f.d.scanGame(t.Context(), f.game, cfg, true)
	removed, retry := f.push(t, 0), f.push(t, 1)
	f.reject(t, removed, pb.PushSaveError_PUSH_SAVE_ERROR_SAVE_REMOVED)
	f.reject(t, retry, pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE)
	f.reject(t, f.push(t, 2), pb.PushSaveError_PUSH_SAVE_ERROR_INVALID_INPUT)
	ackPush(t, f.d, f.ws, 3)
	// Leave the fifth upload waiting for its original receipt.
	f.configureSaves(t)
	if countEventType(f.ws, "pushSave") != 6 || f.push(t, 5).FileName != removed.FileName {
		t.Fatal("restore should only wake the removed save")
	}
	ackPush(t, f.d, f.ws, 4)
	ackPush(t, f.d, f.ws, 5)
	if got := f.d.Status().Delivery; got.Pending != 0 || got.Retrying != 1 || got.Failed != 1 {
		t.Fatalf("restore disturbed unrelated deliveries: %+v", got)
	}
	f.tick(t, time.Second)
	if p := f.push(t, 6); p.FileName != retry.FileName || !proto.Equal(p.ParsedAt, retry.ParsedAt) {
		t.Fatal("restore changed the scheduled retry")
	}
}

func TestDeliveryRestoreAfterExclusion(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		f.event(t)
		removed := f.push(t, 0)
		f.reject(t, removed, pb.PushSaveError_PUSH_SAVE_ERROR_SAVE_REMOVED)
		f.configureSaves(t, removed.FileName)
		f.edit("B")
		f.event(t)
		f.configureSaves(t, removed.FileName)
		f.d.announceOnline(t.Context())
		f.tick(t, time.Hour)
		if countEventType(f.ws, "pushSave") != 1 || len(f.runner.calls) != 1 {
			t.Fatal("excluded save was retried")
		}
		// The parser's logical name may differ from the file or directory.
		f.configureSaves(t, removed.Identity.Name)
		f.configureSaves(t, removed.Identity.Name)
		if countEventType(f.ws, "pushSave") != 1 {
			t.Fatal("config still excluding the removed identity reopened uploads")
		}
		f.configureSaves(t)
		f.persist(t, 1, true)
		f.checkSettled(t, "B")
	})
}

func TestDeliveryRejectsWrongParserGame(t *testing.T) {
	for _, name := range []string{"Hero", ""} {
		t.Run("name="+name, func(t *testing.T) {
			f := newSyncFixture("d2r")
			f.event(t)
			f.persist(t, 0, true)
			f.edit("B")
			state := f.runner.results[f.game]
			state.Identity = Identity{GameID: "palworld", SaveName: name}
			clear(state.Sections)
			f.event(t)
			if countEventType(f.ws, "pushSave") != 1 || countEventType(f.ws, "parseFailed") != 1 ||
				countEventType(f.ws, "parseCompleted") != 1 {
				t.Fatal("contradictory game identity accepted as complete")
			}
			state.Identity = Identity{GameID: f.game, SaveName: "Hero"}
			f.event(t)
			if p := f.persist(t, 1, true); p.Identity.Name != "Hero" || len(f.stored) != 0 {
				t.Fatal("valid explicit clear failed")
			}
		})
	}
}

func TestDeliveryOverwrittenSlotReleasesFormerSave(t *testing.T) {
	for _, removed := range []bool{false, true} {
		t.Run(fmt.Sprintf("removed=%t", removed), func(t *testing.T) {
			f := newSyncFixture("d2r")
			times := map[string]time.Time{}
			f.d.fs = timedSlots{f.fs, times}
			write := func(file, name string, modified int64) {
				path := filepath.Join(filepath.Dir(f.path), file)
				times[path] = time.Unix(modified, 0)
				f.fs.files[path] = []byte(name)
				f.runner.results[f.game].Identity.SaveName = name
				f.d.handleFileEvent(t.Context(), FileEvent{Path: path, Op: FileModify})
			}
			write("A.d2s", "X", 1)
			ackPush(t, f.d, f.ws, 0)
			write("B.d2s", "Y", 4)
			if removed {
				f.reject(t, f.push(t, 1), pb.PushSaveError_PUSH_SAVE_ERROR_SAVE_REMOVED)
			} else {
				ackPush(t, f.d, f.ws, 1)
			}
			write("A.d2s", "Y", 3)
			if countEventType(f.ws, "pushSave") != 2 {
				t.Fatal("ineligible Y displaced its owner")
			}
			write("C.d2s", "X", 2)
			if p := f.persist(t, 2, true); p.Identity.Name != "X" || p.FileName != "C.d2s" {
				t.Fatal("replacement X lost to a former slot")
			}
		})
	}
}

func TestDeliveryDirectoryRetryAfterFilteredOffer(t *testing.T) {
	f := newSyncFixture("palworld")
	mgr, _, reg, publish := signedUpdates(t, f.game)
	pluginmgr.WithDaemonVersion("1.0.0")(mgr)
	info := reg.manifest[f.game]
	info.Unit, info.Members = unitDirectory, palworldMembers()
	reg.manifest[f.game] = info
	f.d.plugins = mgr
	f.d.announceOnline(t.Context())
	first := f.push(t, 0)
	publish("2.0.0")
	next := reg.manifest[f.game]
	next.MinDaemonVersion = "2.0.0"
	reg.manifest[f.game] = next
	f.d.handlePluginAvailable(t.Context(), &pb.PluginAvailable{GameId: f.game, Version: next.Version})
	if _, found := f.d.pluginUnitInfo(t.Context(), f.game); found || reg.loads != 1 {
		t.Fatal("fixture did not retain the active parser with a filtered offer")
	}
	f.reject(t, first, pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE)
	f.tick(t, time.Second)
	replay := f.persist(t, 1, true)
	if len(f.runner.calls) != 2 || !bytes.Equal(f.runner.calls[0].SaveBytes, f.runner.calls[1].SaveBytes) ||
		!proto.Equal(replay.ParsedAt, first.ParsedAt) || replay.GetPushId() == first.GetPushId() {
		t.Fatal("retry lost the active directory contract or revision")
	}
}

func TestDeliveryCacheOmitsWireMetadata(t *testing.T) {
	a, b := newSyncFixture("d2r"), newSyncFixture("d2r")
	state := b.runner.results[b.game]
	state.Identity.Extra = map[string]any{"value": "synthetic"}
	state.Identity.DisplayName = "display"
	state.Summary = strings.Repeat("s", 1<<20)
	a.event(t)
	b.event(t)
	p := b.push(t, 0)
	if p.Summary != state.Summary || p.Identity.DisplayName != state.Identity.DisplayName ||
		p.Identity.Extra.GetFields()["value"].GetStringValue() != "synthetic" {
		t.Fatal("missing wire metadata")
	}
	if !reflect.DeepEqual(a.d.pending[a.key()].candidate, b.d.pending[b.key()].candidate) {
		t.Error("pending cache retained wire metadata")
	}
	ackPush(t, a.d, a.ws, 0)
	ackPush(t, b.d, b.ws, 0)
	if !reflect.DeepEqual(a.d.lastPushedSectionHashes[a.key()], b.d.lastPushedSectionHashes[b.key()]) {
		t.Error("confirmed cache retained wire metadata")
	}
}
