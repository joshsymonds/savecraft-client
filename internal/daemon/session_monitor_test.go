package daemon

import (
	"testing"
	"time"
)

// Restore a cached configuration before the account callback, as happens
// during startup. Control exactly when queued work starts for both races.
func TestSessionRequeuesColdScan(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		d := f.d
		q := &fileQueue{jobs: make(map[gamePath]fileJob)}
		d.work = q
		clear(d.watchedDirs)
		d.hasAnnounced = false
		d.announceOnline(t.Context())
		old, ok := q.jobs[f.key()]
		if !ok || old.quiet {
			t.Fatal("missing first-connect inventory")
		}
		d.handleSourceLinked(t.Context(), "")
		d.processFile(t.Context(), old)
		if len(f.runner.calls) != 0 {
			t.Fatal("retired work parsed")
		}
		if len(q.jobs) != 1 || q.order.Len() != 1 {
			t.Fatal("link dropped or duplicated work")
		}
		d.processFile(t.Context(), q.pop())
		confirmDelivery(t, d, f.ws, 0)
		if d.Status().Delivery != (DeliveryStatus{}) {
			t.Fatal("new session never confirmed")
		}
		d.handleSourceLinked(t.Context(), "")
		if len(q.jobs) != 0 {
			t.Fatal("duplicate confirmation enqueued work")
		}
		d.announceOnline(t.Context())
		d.handleSourceLinked(t.Context(), "")
		job := q.pop()
		if job.path != f.path || !job.quiet {
			t.Fatal("missing quiet reconnect inventory")
		}
		d.processFile(t.Context(), job)
		if len(f.runner.calls) != 1 {
			t.Fatal("ordinary reconnect reparsed confirmed save")
		}
	})
}

func TestSessionFencesPriorReceipt(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		d := f.d
		d.announceOnline(t.Context())
		old := ackBytes(t, f.push(t, 0))
		d.handleSourceLinked(t.Context(), "")
		d.handleCommand(t.Context(), old)
		if d.Status().Delivery.Pending != 1 || len(d.lastPushedSectionHashes) != 0 {
			t.Fatal("stale receipt settled new session")
		}
		f.persist(t, 1, true)
		f.checkSettled(t, "A")
	})
}

func TestSessionRespectsDisabledGames(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		d := f.d
		q := &fileQueue{jobs: make(map[gamePath]fileJob)}
		d.work = q
		d.announceOnline(t.Context())
		cfg := d.cfg.Games[f.game]
		cfg.Enabled = false
		d.storeGameCfg(f.game, cfg)
		d.handleSourceLinked(t.Context(), "")
		for _, job := range q.jobs {
			d.processFile(t.Context(), job)
		}
		if len(f.runner.calls) != 0 || len(d.pending) != 0 {
			t.Fatal("disabled work dispatched")
		}
	})
}

func TestQueuedRotationUsesNewestSlot(t *testing.T) {
	const a = "/saves/d2r/A.d2s"
	const b = "/saves/d2r/B.d2s"
	files := timedSlots{d2rFS(), map[string]time.Time{a: time.Unix(1, 0), b: time.Unix(2, 0)}}
	files.dirs["/saves/d2r"] = []string{"A.d2s", "B.d2s"}
	files.files[a] = []byte("old")
	files.files[b] = []byte("latest")
	ws := newFakeWSClient()
	ws.isConnected = true
	d := New(d2rConfig(), files, newFakeWatcher(), &slotRunner{shared: true}, ws, nil, nil, testLogger())
	q := &fileQueue{jobs: make(map[gamePath]fileJob)}
	d.work = q
	d.announceOnline(t.Context())
	for q.order.Len() > 0 {
		d.processFile(t.Context(), q.pop())
	}
	if n := countEventType(ws, "pushSave"); n != 1 {
		t.Fatalf("got %d snapshots for one identity", n)
	}
	if p := confirmDelivery(t, d, ws, 0); p.Summary != "latest" {
		t.Fatal("old slot won")
	}
}
