package daemon

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/wsconn"
)

func TestEnrollmentRestart(t *testing.T) {
	for _, retirement := range []string{"source change", "game removed", "disabled with refused path"} {
		t.Run(retirement, func(t *testing.T) {
			dir := t.TempDir()
			start := func(source string) *syncFixture {
				f := newSyncFixture("d2r")
				d := f.d
				d.cfg.SourceUUID = source
				d.configDir = dir
				d.allowedSaveRoots = []string{"/saves"}
				clear(d.cfg.Games)
				clear(d.watchedDirs)
				d.hasAnnounced = false
				d.loadCachedConfig(t.Context())
				d.announceOnline(t.Context())
				return f
			}
			f := start("first")
			apply := func(enabled bool, path string) {
				f.d.handleConfigUpdate(t.Context(), &pb.ConfigUpdate{Games: map[string]*pb.GameConfig{
					f.game: {Enabled: enabled, SavePath: path, FileExtensions: []string{".d2s"}},
				}})
			}
			apply(true, "/saves/d2r")
			f = start("first")
			f.d.handleSourceLinked(t.Context(), "user")
			apply(true, "/saves/d2r")
			p := f.push(t, 0)
			source := "first"
			switch retirement {
			case "source change":
				source = "second"
			case "game removed":
				f.d.handlePushSaveResult(
					t.Context(),
					&pb.PushSaveResult{
						GameId: f.game,
						PushId: p.PushId,
						Error:  pb.PushSaveError_PUSH_SAVE_ERROR_GAME_REMOVED,
					},
				)
			default:
				apply(false, "/outside")
				if f.d.cfg.Games[f.game].Enabled || len(f.d.pending) != 0 || len(f.d.watchedDirs) != 0 {
					t.Error("refused path kept prior enrollment active")
				}
			}
			restarted := start(source)
			if restarted.fs.readFileCount != 0 || countEventType(restarted.ws, "scanStarted") != 0 ||
				len(restarted.d.watchedDirs) != 0 {
				t.Fatal("retired enrollment scanned before fresh configuration")
			}
		})
	}
}

func TestDeliveryRetiredBeforeWrite(t *testing.T) {
	for _, change := range []string{"socket", "account", "config"} {
		t.Run(change, func(t *testing.T) {
			f := newSyncFixture("d2r")
			d := f.d
			socket := &rotatingConnection{f.ws, 1}
			d.ws = socket
			done := make(chan struct{})
			func() {
				d.compressionMu.Lock()
				defer d.compressionMu.Unlock()
				go func() {
					defer close(done)
					d.parseAndPush(t.Context(), f.game, f.path, "Hammerdin.d2s", nil, true)
				}()
				waitFor(t, func() bool { d.mu.RLock(); defer d.mu.RUnlock(); return len(d.attempts) == 1 })
				d.mu.Lock()
				defer d.mu.Unlock()
				switch change {
				case "socket":
					socket.generation++
				case "account":
					d.resetSession()
				case "config":
					d.invalidateGame(f.game)
				}
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("write stalled")
			}
			if countEventType(f.ws, "pushSave") != 0 {
				t.Fatal("retired snapshot sent")
			}
			d.announceOnline(t.Context())
			f.persist(t, 0, true)
			f.checkSettled(t, "A")
		})
	}
}

func TestManualUnlinkReplaysInventory(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		d := f.d
		d.hasAnnounced = false
		d.handleSourceLinked(t.Context(), "first")
		d.announceOnline(t.Context())
		old := f.persist(t, 0, true)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { _, _, err := d.RequestUnlink(ctx); done <- err }()
		waitFor(t, func() bool { return countEventType(f.ws, "unlinkSource") == 1 })
		d.handleRefreshLinkCodeResult(
			ctx,
			&pb.RefreshLinkCodeResult{LinkCode: "123456", ExpiresAt: timestamppb.New(time.Now().Add(time.Hour))},
		)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		d.handleCommand(ctx, ackBytes(t, old))
		if d.Status().Delivery.Pending != 1 {
			t.Fatal("missing unlinked upload")
		}
		f.persist(t, 1, true)
		f.checkSettled(t, "A")
	})
}

func TestDeliveryPendingWhileQueued(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		q := &fileQueue{jobs: make(map[gamePath]fileJob)}
		f.d.work = q
		f.event(t)
		f.event(t)
		if got := f.d.Status().Delivery; got.Pending != 1 {
			t.Errorf("queued delivery = %+v", got)
		}
		job := q.pop()
		if got := f.d.Status().Delivery; got.Pending != 1 {
			t.Errorf("dequeued delivery = %+v", got)
		}
		f.d.processFile(t.Context(), job)
		if got := f.d.Status().Delivery; got.Pending != 1 {
			t.Fatalf("awaiting ACK = %+v", got)
		}
		f.persist(t, 0, true)
		if got := f.d.Status().Delivery; got != (DeliveryStatus{}) {
			t.Fatal(got)
		}
	})
}

type pausedWrite struct {
	*rotatingConnection
	release chan struct{}
}

func (w *pausedWrite) SendSession(session uint64, data []byte) error {
	<-w.release
	if session != w.Session() {
		return wsconn.ErrDisconnected
	}
	return w.Send(data)
}

func TestDisableDuringAdmittedWrite(t *testing.T) {
	t.Run("same socket", func(t *testing.T) { checkDisableDuringWrite(t, false) })
	t.Run("replaced socket", func(t *testing.T) { checkDisableDuringWrite(t, true) })
}

func checkDisableDuringWrite(t *testing.T, replace bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("d2r")
		d := f.d
		w := &pausedWrite{&rotatingConnection{f.ws, 1}, make(chan struct{})}
		d.ws = w
		go d.parseAndPush(t.Context(), f.game, f.path, "Hammerdin.d2s", nil, true)
		synctest.Wait()
		if len(d.attempts) != 1 {
			t.Fatal("expected a write awaiting transmission")
		}
		go d.handleConfigUpdate(t.Context(), &pb.ConfigUpdate{Games: map[string]*pb.GameConfig{
			f.game: {Enabled: false},
		}})
		synctest.Wait()
		if !d.Status().Games[f.game].Enabled || len(d.attempts) != 1 {
			t.Error("disabled the game before the admitted write completed")
		}
		if replace {
			w.generation++
		}
		close(w.release)
		synctest.Wait()
		if replace {
			if !d.Status().Games[f.game].Enabled || len(f.ws.sentEventTypes()) != 0 {
				t.Fatal("retired disable committed after waiting for transmission")
			}
			d.announceOnline(t.Context())
			f.persist(t, 0, true)
			return
		}
		if d.Status().Games[f.game].Enabled || len(d.attempts) != 0 ||
			countEventType(f.ws, "pushSave") != 1 || countEventType(f.ws, "configResult") != 1 {
			t.Fatal("disable did not follow the single admitted write")
		}
	})
}

func TestDeliveryCachedEnrollmentWaitsForAccountAndConfig(t *testing.T) {
	for _, order := range []string{"link first", "config first", "retired config", "disabled", "refused"} {
		t.Run(order, func(t *testing.T) {
			f := newSyncFixture("d2r")
			d := f.d
			socket := &rotatingConnection{f.ws, 1}
			d.ws = socket
			d.configDir, d.cfg.SourceUUID = t.TempDir(), "synthetic"
			d.allowedSaveRoots = testAllSaveRoots()
			if err := saveConfigCache(d.configDir, d.cfg.SourceUUID, d.cfg.Games); err != nil {
				t.Fatal(err)
			}
			clear(d.cfg.Games)
			clear(d.watchedDirs)
			d.hasAnnounced = false
			d.loadCachedConfig(t.Context())
			d.announceOnline(t.Context())
			if len(d.monitoring) == 0 || f.fs.readFileCount != 0 || countEventType(f.ws, "pushSave") != 0 {
				t.Fatal("cached monitoring read or uploaded a save before enrollment confirmation")
			}
			if order == "retired config" {
				f.configureSaves(t)
				socket.generation++
				d.announceOnline(t.Context())
			}
			if order == "config first" {
				f.configureSaves(t)
			} else {
				d.handleSourceLinked(t.Context(), "second")
			}
			f.edit("B")
			f.event(t)
			if order == "link first" {
				checkWaitingForConfig(t, d)
				d.reconcile(t.Context())
				checkWaitingForConfig(t, d)
			}
			if countEventType(f.ws, "pushSave") != 0 || countEventType(f.ws, "parseCompleted") != 0 {
				t.Fatal("delivered a save before both responses")
			}
			switch order {
			case "config first":
				d.handleSourceLinked(t.Context(), "second")
			case "disabled", "refused":
				update := &pb.ConfigUpdate{}
				if order == "refused" {
					d.allowedSaveRoots = []string{"/saves"}
					update.Games = map[string]*pb.GameConfig{f.game: {Enabled: true, SavePath: "/outside"}}
				}
				d.handleConfigUpdate(t.Context(), update)
				f.tick(t, time.Hour)
				if countEventType(f.ws, "pushSave") != 0 || d.Status().Delivery != (DeliveryStatus{}) {
					t.Fatal("unenrolled cached game delivered")
				}
				return
			default:
				f.configureSaves(t)
			}
			f.persist(t, 0, true)
			if d.DeliveryTitle() != deliveryConnected || d.Status().Delivery.ConfigPending {
				t.Fatal("configuration wait survived confirmation and upload")
			}
			f.checkSettled(t, "B")
		})
	}
}

func TestDeliveryQueuedEditOnReplacementSocket(t *testing.T) {
	for _, user := range []string{"first", "second"} {
		t.Run(user, func(t *testing.T) {
			f := newSyncFixture("d2r")
			d := f.d
			socket := &rotatingConnection{f.ws, 1}
			d.ws = socket
			d.handleSourceLinked(t.Context(), "first")
			d.announceOnline(t.Context())
			f.persist(t, 0, true)
			f.edit("B")
			f.runner.results[f.game].Identity.SaveName = ""
			q := &fileQueue{jobs: make(map[gamePath]fileJob)}
			d.work = q
			f.event(t)
			socket.generation++
			d.processFile(t.Context(), q.pop())
			d.announceOnline(t.Context())
			d.processFile(t.Context(), q.pop())
			if countEventType(f.ws, "pushSave") != 1 || countEventType(f.ws, "parseCompleted") != 0 {
				t.Fatal("queued edit crossed sockets before confirmation")
			}
			d.work = nil
			want := "Hero"
			if user == "second" {
				f.configureSaves(t)
				want = unknownSaveName
			}
			d.handleSourceLinked(t.Context(), user)
			if p := f.persist(t, 1, true); p.Identity.Name != want {
				t.Fatalf("player %q, want %q", p.Identity.Name, want)
			}
			f.checkSettled(t, "B")
		})
	}
}

func TestRetiredParseCompletion(t *testing.T) {
	for _, change := range []string{"socket", "account"} {
		t.Run(change, func(t *testing.T) {
			f := newSyncFixture("d2r")
			d := f.d
			socket := &rotatingConnection{f.ws, 1}
			d.ws = socket
			runner := &blockingRunner{make(chan struct{}), make(chan struct{}), f.runner.results[f.game]}
			d.runner = runner
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			queue := d.startFileWorker(ctx)
			f.event(t)
			<-runner.started
			func() {
				d.compressionMu.Lock()
				defer d.compressionMu.Unlock()
				close(runner.release)
				// Identity resolution marks a successful parse while compression
				// still prevents publication of the completion frame.
				waitFor(t, func() bool {
					d.mu.Lock()
					defer d.mu.Unlock()
					_, resolved := d.lastKnownSaveNames[f.key()]
					return resolved
				})
				if change == "socket" {
					socket.generation++
				} else {
					d.handleSourceLinked(t.Context(), "replacement")
				}
			}()
			waitFor(t, func() bool {
				queue.mu.Lock()
				defer queue.mu.Unlock()
				return queue.active.path == ""
			})
			cancel()
			<-queue.done
			if countEventType(f.ws, "parseStarted") != 1 || len(f.ws.sentEventTypes()) != 1 {
				t.Fatalf("retired scan sent %v", f.ws.sentEventTypes())
			}
		})
	}
}

type retiredRunner struct {
	*fakeRunner
	retire func()
}

func (r retiredRunner) Run(ctx context.Context, id, name string, data []byte, status func(string)) (*GameState, error) {
	r.retire()
	status("old progress")
	return r.fakeRunner.Run(ctx, id, name, data, status)
}

func TestRetiredParseProgress(t *testing.T) {
	f := newSyncFixture("d2r")
	f.d.runner = retiredRunner{f.runner, func() { f.d.unwatchGame(t.Context(), f.game) }}
	f.event(t)
	if got := f.ws.sentEventTypes(); len(got) != 1 || got[0] != "parseStarted" {
		t.Fatalf("retired scan sent %v", got)
	}
}

func TestDisconnectedEditStaysPendingUntilAccountConfirmed(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		d := f.d
		socket := &rotatingConnection{f.ws, 1}
		d.ws = socket
		d.handleSourceLinked(t.Context(), "first")
		d.announceOnline(t.Context())
		f.persist(t, 0, true)

		socket.generation, f.ws.isConnected = 0, false
		for _, value := range []string{"B", "C"} {
			f.edit(value)
			f.event(t)
			if status := d.Status().Delivery; status.Pending != 1 || status.Failed != 0 {
				t.Fatalf("offline edit invisible: %+v", status)
			}
		}
		socket.generation, f.ws.isConnected = 2, true
		d.announceOnline(t.Context())
		f.tick(t, time.Minute)
		if countEventType(f.ws, "pushSave") != 1 {
			t.Fatal("sent before link confirmation")
		}
		d.handleSourceLinked(t.Context(), "first")
		f.persist(t, 1, true)
		f.checkSettled(t, "C")
	})
}
