package daemon

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

func TestEnrollmentQueuedAfterSameAccountLink(t *testing.T) {
	t.Run("removed", func(t *testing.T) { checkLinkFirstEdit(t, false) })
	t.Run("retained", func(t *testing.T) { checkLinkFirstEdit(t, true) })
}

func checkLinkFirstEdit(t *testing.T, keep bool) {
	t.Helper()
	ctx := t.Context()
	f := newSyncFixture("d2r")
	d := f.d
	socket := &rotatingConnection{f.ws, 1}
	d.ws = socket
	d.handleSourceLinked(ctx, "same")
	d.announceOnline(ctx)
	f.persist(t, 0, true)

	socket.generation, f.ws.isConnected = 0, false
	f.edit("offline")
	f.event(t)
	socket.generation, f.ws.isConnected = 2, true
	d.announceOnline(ctx)

	// Hold the file worker while confirmation makes the offline edit eligible.
	q := &fileQueue{jobs: make(map[gamePath]fileJob)}
	d.work = q
	d.handleSourceLinked(ctx, "same")
	f.tick(t, time.Minute)
	job := q.pop()
	if job.key() != f.key() || d.pending[f.key()] == nil {
		t.Fatal("expected the offline edit to be ready for delivery")
	}

	root := filepath.FromSlash("/saves/other")
	f.fs.dirs[root] = nil
	started, release := make(chan struct{}), make(chan struct{})
	d.fs = &receiptPausedStat{f.fs, root, started, release}
	d.prepared = make(chan func(context.Context))
	update := &pb.ConfigUpdate{Games: map[string]*pb.GameConfig{"other": {Enabled: true, SavePath: root}}}
	if keep {
		update.Games[f.game] = enrollmentCommand(filepath.Dir(f.path)).GetConfigUpdate().Games[f.game]
	}
	d.handleConfigUpdate(ctx, update)
	<-started
	d.processFile(ctx, job)
	f.tick(t, time.Minute)
	if len(f.runner.calls) != 1 || countEventType(f.ws, "pushSave") != 1 || len(q.jobs) != 0 {
		t.Errorf("offline edit ran during path lookup: events=%v queued=%d", f.ws.sentEventTypes(), len(q.jobs))
	}
	if status := d.Status().Delivery; !status.ConfigPending || status.Pending != 1 {
		t.Errorf("offline edit should wait for enrollment: %+v", status)
	}

	d.work = nil
	close(release)
	(<-d.prepared)(ctx)
	f.tick(t, time.Second)
	if !d.cfg.Games["other"].Enabled || d.cfg.Games[f.game].Enabled != keep || d.deliveryBlocked(2) {
		t.Fatalf("replacement enrollment did not settle: games=%v delivery=%+v", d.cfg.Games, d.Status().Delivery)
	}
	if keep {
		f.persist(t, 1, true)
		f.checkSettled(t, "offline")
	} else if len(f.runner.calls) != 1 || countEventType(f.ws, "pushSave") != 1 || len(d.pending) != 0 {
		t.Fatalf("removed game retained work or uploaded: %v", f.ws.sentEventTypes())
	}
}
