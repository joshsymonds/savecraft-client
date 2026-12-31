package daemon

import (
	"testing"
	"time"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

func TestSharedPathDelivery(t *testing.T) {
	f := newSyncFixture("d2r")
	d, ctx := f.d, t.Context()
	d.allowedSaveRoots = testAllSaveRoots()
	cfg := d.cfg.Games[f.game]
	d.storeGameCfg("other", cfg)
	f.runner.results["other"] = &GameState{
		Identity: Identity{GameID: "other", SaveName: "Neighbor"},
		Sections: f.runner.results[f.game].Sections,
	}
	// Both games admit exactly the same basename and bytes.
	d.scanGame(ctx, f.game, cfg, false)
	d.scanGame(ctx, "other", cfg, false)
	if got := d.Status().Delivery.Pending; got != 2 {
		t.Fatalf("independent attempts pending = %d, want 2", got)
	}
	ackPush(t, d, f.ws, 1)
	if got := d.Status().Delivery.Pending; got != 1 {
		t.Fatalf("after second game's receipt: %d pending", got)
	}
	ackPush(t, d, f.ws, 0)
	f.event(t)
	if len(f.runner.calls) != 2 || d.Status().Delivery != (DeliveryStatus{}) {
		t.Fatal("unchanged shared input did not retain both confirmations")
	}

	// A single watcher event must schedule both games even when the worker
	// has not dequeued either one yet. Neither parser knows the name this time.
	q := &fileQueue{jobs: make(map[gamePath]fileJob)}
	d.work = q
	f.edit("B")
	f.runner.results[f.game].Identity.SaveName = ""
	f.runner.results["other"].Identity.SaveName = ""
	f.event(t)
	if got := d.Status().Delivery.Pending; got != 2 {
		t.Fatalf("queued deliveries = %d, want 2", got)
	}
	for range 2 {
		d.processFile(ctx, q.pop())
	}
	edits := map[string]*pb.PushSave{}
	for _, n := range []int{2, 3} {
		p := f.push(t, n)
		edits[p.GameId] = p
	}
	if edits[f.game].GetIdentity().GetName() != "Hero" || edits["other"].GetIdentity().GetName() != "Neighbor" {
		t.Fatalf("crossed identities: %v", edits)
	}
	for _, p := range edits {
		d.handlePushSaveResult(ctx, &pb.PushSaveResult{
			GameId: p.GameId, PushId: p.PushId, Error: pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE,
		})
	}
	if got := d.Status().Delivery.Retrying; got != 2 {
		t.Fatalf("retrying = %d, want 2", got)
	}
	d.handleConfigUpdate(ctx, &pb.ConfigUpdate{Games: map[string]*pb.GameConfig{
		f.game:  {Enabled: true, SavePath: cfg.SavePath, FileExtensions: cfg.FileExtensions},
		"other": {SavePath: cfg.SavePath},
	}})
	d.handleCommand(ctx, ackBytes(t, edits["other"]))
	if got := d.Status().Delivery; got != (DeliveryStatus{Retrying: 1}) {
		t.Fatalf("disabling other game disturbed survivor: %+v", got)
	}
	f.tick(t, time.Second)
	job := q.pop()
	if job.game != f.game || len(q.jobs) != 0 {
		t.Fatalf("retry queued for %q with %d more jobs", job.game, len(q.jobs))
	}
	d.processFile(ctx, job)
	p := f.persist(t, 4, true)
	if p.GameId != f.game || p.GetPushId() == edits[f.game].GetPushId() {
		t.Fatal("expected a fresh attempt for the surviving game")
	}
	d.work = nil
	f.checkSettled(t, "B")
}
