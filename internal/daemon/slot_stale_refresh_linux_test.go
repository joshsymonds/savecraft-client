package daemon

import (
	"io/fs"
	"slices"
	"testing"
)

type slotOpeningStat struct {
	*sweepSlots
	before func()
}

func (s *slotOpeningStat) Stat(path string) (fs.FileInfo, error) {
	if path == sweepA && s.before != nil {
		before := s.before
		s.before = nil
		before()
	}
	return s.sweepSlots.Stat(path)
}

func TestSlotSweepLiveReadStartedBeforeWalk(t *testing.T) {
	for _, data := range []string{"a4", "a3"} {
		t.Run(data, func(t *testing.T) {
			s := newSlotSweep(true)
			s.write(sweepA, "a3", 3)
			s.d.announceOnline(t.Context())
			s.drain(t)

			// The live scan already has an order when the sweep starts.
			// Let the sweep see A at t1 and B at t2 before A's opening stat.
			s.write(sweepA, "a1", 1)
			s.write(sweepB, "b2", 2)
			ctx := t.Context()
			var batch *scanBatch
			s.d.fs = &slotOpeningStat{s.sweepSlots, func() {
				req := scanRequest{cfg: s.d.cfg.Games["d2r"], quiet: true, poll: true, session: s.d.socketSession()}
				batch, _ = s.d.beginInventory(ctx, "d2r", req)
				s.d.scanRoot(ctx, batch, sweepRoot)
				s.write(sweepA, data, 4)
			}}
			s.live(t, sweepA)
			s.step(t)

			want := []string{"a3"}
			if data != "a3" {
				want = append(want, data)
			}
			if !slices.Equal(s.confirmed, want) || s.d.Status().Delivery != (DeliveryStatus{}) {
				t.Fatalf("live read did not settle before publication: %v", s.confirmed)
			}
			if batch == nil || !s.d.commitCoverage(ctx, batch) {
				t.Fatal("stale inventory did not publish")
			}
			order := &s.d.work.order
			if order.Len() != 2 || order.Front().Value != (gamePath{"d2r", sweepB}) {
				t.Fatal("expected the stale sweep to queue B before A")
			}
			s.drain(t)
			if !slices.Equal(s.confirmed, want) || s.d.Status().Delivery != (DeliveryStatus{}) {
				t.Fatalf("stale sweep displaced live A: got %v, want %v", s.confirmed, want)
			}
		})
	}
}
