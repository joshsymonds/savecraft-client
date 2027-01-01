package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

func TestReceiptReadRecovery(t *testing.T) {
	for _, outcome := range []string{"confirmed", "rejected", "retryable"} {
		t.Run(outcome, func(t *testing.T) {
			bothUnits(t, func(t *testing.T, f *syncFixture) {
				t.Helper()
				synctest.Test(t, func(t *testing.T) {
					f.event(t)
					initial := f.persist(t, 0, outcome == "confirmed")
					switch outcome {
					case "rejected":
						f.reject(t, initial, pb.PushSaveError_PUSH_SAVE_ERROR_INVALID_INPUT)
					case "retryable":
						checkReceiptRetryLimit(t, f)
						return
					case "confirmed":
						other := newSyncFixture(f.game)
						other.stored = f.stored
						other.now = f.now.Add(time.Second)
						other.edit("B")
						other.event(t)
						other.persist(t, 0, true)
					}

					f.fs.readErrs = map[string]error{f.member: errors.New("busy")}
					f.event(t)
					f.fs.readErrs = nil
					reads := f.fs.readFileCount
					f.tick(t, time.Second)
					if f.fs.readFileCount <= reads || len(f.runner.calls) != 1 ||
						countEventType(f.ws, "pushSave") != 1 {
						t.Fatal("recovery must read the file without parsing or pushing the same input again")
					}
					status := f.d.Status().Delivery
					if outcome == "confirmed" {
						if status != (DeliveryStatus{}) || f.d.lastPushedSectionHashes[f.key()] == nil {
							t.Fatalf("lost confirmation after recovery: %+v", status)
						}
					} else if status.Failed != 1 || !f.d.pending[f.key()].due.IsZero() {
						t.Fatalf("lost rejection after recovery: %+v", status)
					}
					f.edit("C")
					f.event(t)
					f.persist(t, 1, true)
					f.checkSettled(t, "C")
				})
			})
		})
	}
}

func checkReceiptRetryLimit(t *testing.T, f *syncFixture) {
	t.Helper()
	for i := range maxRetries + 1 {
		f.reject(t, f.push(t, i), pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE)
		f.fs.readErrs = map[string]error{f.member: errors.New("busy")}
		reads := f.fs.readFileCount
		f.tick(t, time.Second<<i)
		if (f.fs.readFileCount > reads) != (i < maxRetries) {
			t.Fatalf("unexpected read schedule after attempt %d", i+1)
		}
		f.fs.readErrs = nil
		f.tick(t, time.Minute)
	}
	if countEventType(f.ws, "pushSave") != maxRetries+1 || f.d.Status().Delivery.Failed != 1 {
		t.Fatal("alternating read and upload errors did not exhaust the upload budget")
	}
	f.edit("changed")
	f.event(t)
	f.persist(t, maxRetries+1, true)
}

func TestReceiptRevisionHistory(t *testing.T) {
	f := newSyncFixture("d2r")
	d := f.d
	d.configDir, d.cfg.SourceUUID = t.TempDir(), "device-one"
	d.handleSourceLinked(t.Context(), "same")
	for i := range 32 {
		name := fmt.Sprintf("player-%d", i)
		f.edit(name)
		f.runner.results[f.game].Identity.SaveName = name
		f.event(t)
		f.persist(t, i, true)
	}
	if len(d.lastSnapshot) != 1 {
		t.Errorf("one live slot retained %d revisions", len(d.lastSnapshot))
	}
	// Miss the native removal. A complete inventory must retire the last owner.
	d.scanGame(t.Context(), f.game, d.cfg.Games[f.game], true)
	delete(f.fs.files, f.path)
	f.fs.dirs[filepath.Dir(f.path)] = nil
	d.reconcile(t.Context())
	d.announceOnline(t.Context())
	d.handleSourceLinked(t.Context(), "same")
	if len(d.lastSnapshot) != 0 || len(d.revisions) != 0 {
		t.Errorf("empty inventory retained %d revisions and %d cache entries", len(d.lastSnapshot), len(d.revisions))
	}
}

func TestReceiptRevisionRestart(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		cfg := f.d.cfg
		cfg.ConfigDir, cfg.SourceUUID = t.TempDir(), "device-one"
		start := func(account string) {
			f.d = New(cfg, f.fs, newFakeWatcher(), f.runner, f.ws, f.d.plugins, nil, testLogger())
			f.d.now = func() time.Time { return f.now }
			f.d.handleSourceLinked(t.Context(), account)
			f.configureSaves(t)
			f.d.scanGame(t.Context(), f.game, cfg.Games[f.game], true)
		}
		start("same")
		initial := f.persist(t, 0, false)
		other := newSyncFixture(f.game)
		other.d.cfg.SourceUUID = "device-two"
		other.d.handleSourceLinked(t.Context(), "same")
		other.stored = f.stored
		other.now = f.now.Add(time.Second)
		other.edit("B")
		other.event(t)
		newer := other.persist(t, 0, true)

		f.now = f.now.Add(2 * time.Second)
		start("same")
		replay := f.push(t, 1)
		if !proto.Equal(initial.ParsedAt, replay.ParsedAt) || replay.GetPushId() == initial.GetPushId() ||
			len(replay.Sections) != 2 || !replay.ParsedAt.AsTime().Before(newer.ParsedAt.AsTime()) {
			t.Fatalf("restart replayed %v at %v over intervening %v", initial.ParsedAt, replay.ParsedAt, newer.ParsedAt)
		}
		f.fs.files[f.member] = []byte("changed input, same output")
		start("same")
		if !f.push(t, 2).ParsedAt.AsTime().After(newer.ParsedAt.AsTime()) {
			t.Fatal("new input inherited the old revision")
		}
		f.now = f.now.Add(time.Second)
		start("different")
		if f.push(t, 3).ParsedAt.AsTime().UnixMilli() != f.now.UnixMilli() {
			t.Fatal("different account inherited the old revision")
		}
		f.now = f.now.Add(time.Second)
		cfg.SourceUUID = "replacement"
		start("different")
		if f.push(t, 4).ParsedAt.AsTime().UnixMilli() != f.now.UnixMilli() {
			t.Fatal("different source inherited the old revision")
		}
	})
}

type receiptPausedStat struct {
	*fakeFS
	root             string
	started, release chan struct{}
}

func (s *receiptPausedStat) Stat(path string) (fs.FileInfo, error) {
	if path == s.root && s.started != nil {
		close(s.started)
		<-s.release
		s.started = nil
	}
	return s.fakeFS.Stat(path)
}

func TestReceiptReconnectQueuedConfig(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("d2r")
		d := f.d
		socket := &rotatingConnection{f.ws, 1}
		d.ws = socket
		d.handleSourceLinked(t.Context(), "same")
		d.announceOnline(t.Context())
		f.persist(t, 0, true)
		socket.generation, f.ws.isConnected = 0, false
		f.edit("offline")
		f.event(t)
		socket.generation, f.ws.isConnected = 2, true
		d.announceOnline(t.Context())

		root := filepath.FromSlash("/saves/other")
		f.fs.dirs[root] = nil
		started, release := make(chan struct{}), make(chan struct{})
		d.fs = &receiptPausedStat{f.fs, root, started, release}
		d.prepared = make(chan func(context.Context))
		d.handleConfigUpdate(t.Context(), &pb.ConfigUpdate{Games: map[string]*pb.GameConfig{
			"other": {Enabled: true, SavePath: root},
		}})
		<-started
		d.handleSourceLinked(t.Context(), "same")
		f.tick(t, time.Minute)
		close(release)
		(<-d.prepared)(t.Context())
		f.tick(t, time.Minute)
		if countEventType(f.ws, "pushSave") != 1 || len(f.runner.calls) != 1 || len(d.pending) != 0 ||
			!d.cfg.Games["other"].Enabled || d.deliveryBlocked(2) {
			t.Fatalf("queued enrollment mishandled offline edit: %v, games=%v", f.ws.sentEventTypes(), d.cfg.Games)
		}
	})
}

func TestRevisionCacheProfileIsolation(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "profile")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, revisionCacheFile)
	neighbor := filepath.Join(parent, "neighbor")
	if err := os.WriteFile(neighbor, []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(neighbor, path); err != nil {
		t.Fatal(err)
	}
	f := newSyncFixture("d2r")
	cfg := f.d.cfg
	cfg.SourceUUID, cfg.ConfigDir = "device-CANARY", dir
	d := New(cfg, f.fs, newFakeWatcher(), f.runner, f.ws, f.d.plugins, nil, testLogger())
	d.handleSourceLinked(t.Context(), "account-CANARY")
	d.scanGame(t.Context(), f.game, cfg.Games[f.game], true)
	if data, err := os.ReadFile(neighbor); err != nil || string(data) != "preserve" {
		t.Fatal("revision publication modified a linked neighbor")
	}
	info, err := os.Stat(path)
	if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("revision cache permissions: %v %v", info, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || bytes.Contains(data, []byte("CANARY")) || bytes.Contains(data, []byte(filepath.Base(f.path))) {
		t.Fatal("revision cache exposed a profile identifier or save name")
	}
	if len(loadRevisions(cfg)) != 1 {
		t.Fatal("missing outstanding revision in the configured profile")
	}
	cfg.ConfigDir = filepath.Join(parent, "other")
	if len(loadRevisions(cfg)) != 0 {
		t.Fatal("another profile inherited revisions")
	}
}

func TestConflictSurvivesParserActivationAndRestart(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		cfg := f.d.cfg
		cfg.ConfigDir, cfg.SourceUUID = t.TempDir(), "device-one"
		start := func() {
			f.d = New(cfg, f.fs, newFakeWatcher(), f.runner, f.ws, f.d.plugins, nil, testLogger())
			f.d.now = func() time.Time { return f.now }
			f.d.handleSourceLinked(t.Context(), "same")
			f.configureSaves(t)
			f.d.scanGame(t.Context(), f.game, cfg.Games[f.game], true)
		}
		start()
		initial := f.push(t, 0)
		f.reject(t, initial, pb.PushSaveError_PUSH_SAVE_ERROR_CONFLICT)
		for i, action := range []func(){
			func() { f.d.handlePluginReload(t.Context(), f.game) },
			start,
		} {
			f.now = f.now.Add(time.Minute)
			action()
			replay := f.push(t, i+1)
			if !proto.Equal(initial.ParsedAt, replay.ParsedAt) || replay.GetPushId() == initial.GetPushId() {
				t.Errorf(
					"step %d advanced unchanged conflict from %v to %v or reused ID",
					i,
					initial.ParsedAt,
					replay.ParsedAt,
				)
			}
			f.reject(t, replay, pb.PushSaveError_PUSH_SAVE_ERROR_CONFLICT)
		}
		f.edit("C")
		f.event(t)
		if edit := f.persist(t, 3, true); !edit.ParsedAt.AsTime().After(initial.ParsedAt.AsTime()) {
			t.Fatal("a new edit kept the conflicting timestamp")
		}
		f.checkSettled(t, "C")
	})
}

func TestConflictAcrossInterruptedReload(t *testing.T) {
	for _, mode := range []string{"durable", "anonymous", "no-cache"} {
		t.Run(mode, func(t *testing.T) {
			bothUnits(t, func(t *testing.T, f *syncFixture) {
				t.Helper()
				user := "same"
				if mode == "anonymous" {
					user = ""
				}
				if mode != "no-cache" {
					f.d.configDir, f.d.cfg.SourceUUID = t.TempDir(), "device"
				}
				f.d.handleSourceLinked(t.Context(), user)
				f.configureSaves(t)
				f.event(t)
				initial := f.push(t, 0)
				f.reject(t, initial, pb.PushSaveError_PUSH_SAVE_ERROR_CONFLICT)
				f.now = f.now.Add(time.Minute)
				f.fs.readErrs = map[string]error{f.member: errors.New("busy")}
				f.d.handlePluginReload(t.Context(), f.game)
				if countEventType(f.ws, "pushSave") != 1 {
					t.Fatal("sent during failed read")
				}
				f.fs.readErrs = nil
				f.d.handlePluginReload(t.Context(), f.game)
				replay := f.push(t, 1)
				if !proto.Equal(initial.ParsedAt, replay.ParsedAt) {
					t.Fatal("a second reload advanced an unchanged conflict")
				}
				if mode == "anonymous" {
					_, err := os.Stat(filepath.Join(f.d.configDir, revisionCacheFile))
					if !errors.Is(err, fs.ErrNotExist) {
						t.Fatal("anonymous revision persisted")
					}
				}
				f.reject(t, replay, pb.PushSaveError_PUSH_SAVE_ERROR_CONFLICT)
				if mode == "durable" {
					f.d.cfg.ConfigDir = f.d.configDir
					f.d = New(f.d.cfg, f.fs, newFakeWatcher(), f.runner, f.ws, f.d.plugins, nil, testLogger())
					f.d.now = func() time.Time { return f.now }
					f.d.handleSourceLinked(t.Context(), user)
					f.configureSaves(t)
					f.d.scanGame(t.Context(), f.game, f.d.cfg.Games[f.game], true)
					restarted := f.push(t, 2)
					if !proto.Equal(initial.ParsedAt, restarted.ParsedAt) {
						t.Fatal("restart advanced the interrupted conflict")
					}
					f.reject(t, restarted, pb.PushSaveError_PUSH_SAVE_ERROR_CONFLICT)
				}
				next := countEventType(f.ws, "pushSave")
				f.edit("C")
				f.event(t)
				f.persist(t, next, true)
				f.checkSettled(t, "C")
			})
		})
	}
}
