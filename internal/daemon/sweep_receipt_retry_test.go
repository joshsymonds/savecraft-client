package daemon

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// The synthetic filesystem has no reusable change clock. Even without an
// edit, the next inventory must try to read the outstanding save again.
func lockedReceiptSweep(t *testing.T, f *syncFixture) {
	t.Helper()
	f.tick(t, reconcileInterval)
	failures := countEventType(f.ws, "parseFailed")
	f.fs.readErrs = map[string]error{f.member: errors.New("busy")}
	f.d.reconcile(t.Context())
	f.fs.readErrs = nil
	if countEventType(f.ws, "parseFailed") != failures+1 {
		t.Fatal("sweep did not encounter the transient lock")
	}
}

func TestSweepReadRetryPreservesReceipt(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			f.d.scanGame(t.Context(), f.game, f.d.cfg.Games[f.game], false)
			f.persist(t, 0, false)
			lockedReceiptSweep(t, f)
			reads := f.fs.readFileCount
			f.tick(t, time.Second)
			if f.fs.readFileCount <= reads {
				t.Fatal("missing recovery read")
			}
			f.tick(t, time.Second)
			ackPush(t, f.d, f.ws, 0)
			f.tick(t, ackTimeout)
			if len(f.runner.calls) != 1 || countEventType(f.ws, "pushSave") != 1 {
				t.Fatal("unchanged input replayed despite timely receipt")
			}
			f.checkSettled(t, "A")
		})
	})
}

func TestSweepReadRetryBoundsTimeouts(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			f.d.scanGame(t.Context(), f.game, f.d.cfg.Games[f.game], false)
			for i := range maxRetries + 1 {
				f.push(t, i)
				lockedReceiptSweep(t, f)
				// On the final attempt, let the ACK expire while the
				// recovery read is still pending.
				if i == maxRetries {
					f.tick(t, ackTimeout-reconcileInterval)
				} else {
					f.tick(t, time.Second)
					f.tick(t, ackTimeout-reconcileInterval-time.Second)
				}
				if got := countEventType(f.ws, "pushSave"); got != i+1 {
					t.Fatalf("attempt %d bypassed timeout backoff, got %d pushes", i+1, got)
				}
				f.tick(t, time.Second<<i)
			}
			f.tick(t, time.Hour)
			f.d.reconcile(t.Context())
			if countEventType(f.ws, "pushSave") != maxRetries+1 || f.d.Status().Delivery.Failed != 1 {
				t.Fatal("unchanged save did not park after exhausting upload retries")
			}
		})
	})
}

func TestSweepReadRetryReceiptBeforeRecovery(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			f.d.scanGame(t.Context(), f.game, f.d.cfg.Games[f.game], false)
			first := f.persist(t, 0, false)
			f.edit("B")
			lockedReceiptSweep(t, f)
			ackPush(t, f.d, f.ws, 0)
			if f.d.lastPushedSectionHashes[f.key()] == nil || len(f.d.attempts) != 0 {
				t.Fatal("receipt during read backoff did not confirm the original upload")
			}
			f.tick(t, time.Second)
			if next := f.persist(t, 1, true); !next.ParsedAt.AsTime().After(first.ParsedAt.AsTime()) {
				t.Fatal("edit hidden by the lock reused the confirmed revision")
			}
			f.checkSettled(t, "B")
		})
	})
}
