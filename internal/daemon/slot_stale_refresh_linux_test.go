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
	for _, tc := range []struct {
		name, data string
		absent     bool
	}{
		{"a4", "a4", false},
		{"a3", "a3", false},
		{"rotated/changed", "a4", true},
		{"rotated/identical", "a3", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSlotSweep(true)
			s.write(sweepA, "a3", 3)
			s.d.announceOnline(t.Context())
			s.drain(t)

			// The live scan already has an order when the sweep starts.
			// A is either older than B or briefly absent during rotation.
			if tc.absent {
				s.dirs[sweepRoot] = nil
				delete(s.files, sweepA)
				delete(s.times, sweepA)
			} else {
				s.write(sweepA, "a1", 1)
			}
			s.write(sweepB, "b2", 2)
			ctx := t.Context()
			var batch *scanBatch
			s.d.fs = &slotOpeningStat{s.sweepSlots, func() {
				req := scanRequest{cfg: s.d.cfg.Games["d2r"], quiet: true, poll: true, session: s.d.socketSession()}
				batch, _ = s.d.beginInventory(ctx, "d2r", req)
				s.d.scanRoot(ctx, batch, sweepRoot)
				s.write(sweepA, tc.data, 4)
			}}
			s.live(t, sweepA)
			s.step(t)

			want := []string{"a3"}
			if tc.data != "a3" {
				want = append(want, tc.data)
			}
			if !slices.Equal(s.confirmed, want) || s.d.Status().Delivery != (DeliveryStatus{}) {
				t.Fatalf("live read did not settle before publication: %v", s.confirmed)
			}
			if batch == nil || batch.state.failed != 0 || !s.d.commitCoverage(ctx, batch) {
				t.Fatal("stale inventory did not publish")
			}
			order := &s.d.work.order
			wantJobs := 2
			if tc.absent {
				wantJobs = 1
			}
			if order.Len() != wantJobs || order.Front().Value != (gamePath{"d2r", sweepB}) {
				t.Fatal("expected the stale sweep to queue B first")
			}
			s.drain(t)
			if !slices.Equal(s.confirmed, want) || s.d.Status().Delivery != (DeliveryStatus{}) {
				t.Fatalf("stale sweep displaced live A: got %v, want %v", s.confirmed, want)
			}
			// A genuinely newer B must still take ownership.
			s.write(sweepB, "b5", 5)
			s.d.reconcile(ctx)
			s.drain(t)
			want = append(want, "b5")
			if !slices.Equal(s.confirmed, want) || s.d.Status().Delivery != (DeliveryStatus{}) {
				t.Fatalf("fresh sweep did not advance to B: got %v, want %v", s.confirmed, want)
			}
		})
	}
}
