package daemon

import (
	"context"
	"io/fs"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

const (
	sweepRoot = "/saves/d2r"
	sweepA    = sweepRoot + "/A.d2s"
	sweepB    = sweepRoot + "/B.d2s"
	sweepC    = sweepRoot + "/C.d2s"
)

type sweepSlots struct {
	*fakeFS
	times     map[string]time.Time
	afterStat func(string)
	onRead    func(string)
}

func (s *sweepSlots) Stat(path string) (fs.FileInfo, error) {
	info, err := s.fakeFS.Stat(path)
	if err != nil || info.IsDir() {
		return info, err
	}
	modified := s.times[path]
	if s.afterStat != nil {
		s.afterStat(path)
	}
	return slotInfo{stampedFile{info, modified.UnixNano()}, modified}, nil
}

func (s *sweepSlots) ReadSave(ctx context.Context, path string, dst []byte, allowed func(string) bool) error {
	if s.onRead != nil {
		s.onRead(path)
	}
	return s.fakeFS.ReadSave(ctx, path, dst, allowed)
}

type sweepRunner struct{ slotRunner }

func (r *sweepRunner) Run(ctx context.Context, id, name string, data []byte, status func(string)) (*GameState, error) {
	state, err := r.slotRunner.Run(ctx, id, name, data, status)
	if name == filepath.Base(sweepC) {
		state.Identity.SaveName = "other"
	}
	return state, err
}

type slotSweep struct {
	*sweepSlots
	d         *Daemon
	ws        *fakeWSClient
	confirmed []string
}

func newSlotSweep(shared bool) *slotSweep {
	files := &sweepSlots{fakeFS: d2rFS(), times: map[string]time.Time{}}
	files.dirs[sweepRoot] = nil
	ws := newFakeWSClient()
	ws.isConnected = true
	d := New(d2rConfig(), files, newFakeWatcher(), &sweepRunner{slotRunner{shared: shared}}, ws, nil, nil, testLogger())
	d.work = &fileQueue{jobs: map[gamePath]fileJob{}}
	return &slotSweep{sweepSlots: files, d: d, ws: ws}
}

func (s *slotSweep) write(path, data string, tick int64) {
	if _, exists := s.times[path]; !exists {
		s.dirs[sweepRoot] = append(s.dirs[sweepRoot], filepath.Base(path))
	}
	s.files[path], s.times[path] = []byte(data), time.Unix(tick, 123456789)
}

func (s *slotSweep) live(t *testing.T, path string) {
	t.Helper()
	s.d.handleFileEvent(t.Context(), FileEvent{Op: FileModify, Path: path})
}

// Hold the single worker between jobs and acknowledge each push before the next read.
func (s *slotSweep) step(t *testing.T) {
	t.Helper()
	s.d.processFile(t.Context(), s.d.work.pop())
	for len(s.confirmed) < countEventType(s.ws, "pushSave") {
		p := confirmDelivery(t, s.d, s.ws, len(s.confirmed))
		s.confirmed = append(s.confirmed, p.Summary)
	}
}

func (s *slotSweep) drain(t *testing.T) {
	t.Helper()
	for s.d.work.order.Len() > 0 {
		s.step(t)
	}
}

func TestSlotSweepRestoredOwner(t *testing.T) {
	for _, live := range []bool{false, true} {
		s := newSlotSweep(true)
		s.write(sweepA, "a3", 3)
		s.write(sweepB, "b2", 2)
		s.d.announceOnline(t.Context())
		s.drain(t)
		s.write(sweepA, "a1", 1)
		if live {
			for range 2 {
				s.live(t, sweepA)
				s.drain(t)
			}
		}
		s.d.reconcile(t.Context())
		s.drain(t)
		reads := s.readFileCount
		s.d.reconcile(t.Context())
		s.drain(t)
		if s.readFileCount != reads {
			t.Error("settled slots read again on idle poll")
		}
		if !slices.Equal(s.confirmed, []string{"a3", "b2"}) || s.d.Status().Delivery != (DeliveryStatus{}) {
			t.Errorf("live=%t, want a3 then b2, got %v", live, s.confirmed)
		}
	}
}

func TestSlotSweepSlowCoarseRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSlotSweep(false)
		s.write(sweepA, "a", 3)
		s.write(sweepB, "b", 2)
		s.times[sweepA] = time.Unix(3, 0)
		s.onRead = func(path string) {
			if path == sweepA {
				time.Sleep(reconcileInterval)
				s.d.reconcile(t.Context())
				time.Sleep(time.Second)
			}
		}
		s.d.announceOnline(t.Context())
		s.step(t)
		s.step(t)
		if !slices.Equal(s.confirmed, []string{"a", "b"}) {
			t.Fatalf("repeated coarse read overtook waiting save: %v", s.confirmed)
		}
	})
}

func (s *slotSweep) failA(t *testing.T) {
	t.Helper()
	s.write(sweepA, "a2", 2)
	slices.Sort(s.dirs[sweepRoot])
	s.readErrs = map[string]error{sweepA: fs.ErrPermission}
	s.d.announceOnline(t.Context())
	s.drain(t)
	if s.d.Status().Delivery.Retrying != 1 {
		t.Fatal("expected one read retry")
	}
	s.readErrs = nil
	time.Sleep(time.Second)
}

func TestSlotSweepQueuedRetryTie(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSlotSweep(true)
		s.failA(t)
		s.d.retrySaves(t.Context())
		s.write(sweepB, "b2", 2)
		s.d.reconcile(t.Context())
		s.drain(t)
		if len(s.confirmed) != 1 || s.confirmed[0] != "a2" {
			t.Fatalf("want only a2, got %v", s.confirmed)
		}
	})
}

func TestSlotSweepRetryDuringOwnerRegression(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSlotSweep(true)
		s.write(sweepB, "b3", 3)
		s.write(sweepC, "unrelated", 1)
		s.failA(t)
		s.write(sweepC, "changed", 4)
		s.afterStat = func(path string) {
			if path == sweepB {
				s.afterStat = nil
				s.write(sweepB, "b3", 2)
				s.live(t, sweepB)
				s.d.retrySaves(t.Context())
			}
		}
		for range 2 {
			s.d.reconcile(t.Context())
			s.drain(t)
		}
		if !slices.Equal(s.confirmed, []string{"b3", "unrelated", "changed", "a2"}) ||
			s.d.Status().Delivery != (DeliveryStatus{}) {
			t.Fatalf("retry lost path tie: %v", s.confirmed)
		}
	})
}

func TestSlotSweepLiveOwnerDuringWalk(t *testing.T) {
	for _, data := range []string{"a4", "a3"} {
		s := newSlotSweep(true)
		s.write(sweepA, "a3", 3)
		s.d.announceOnline(t.Context())
		s.drain(t)
		s.write(sweepA, "a1", 1)
		s.write(sweepB, "b2", 2)
		s.afterStat = func(path string) {
			if path == sweepB {
				s.afterStat = nil
				s.write(sweepA, data, 4)
				s.live(t, sweepA)
				s.drain(t)
			}
		}
		s.d.reconcile(t.Context())
		s.drain(t)
		want := 2
		if data == "a3" {
			want = 1
		}
		if len(s.confirmed) != want || s.confirmed[want-1] != data {
			t.Errorf("stale poll displaced %s: %v", data, s.confirmed)
		}
	}
}

// The unchanged winner of a restore can itself wait behind a slow,
// unrelated save. Rediscovering that winner must not restart the queue.
func TestSlotSweepWaitingWinner(t *testing.T) {
	s := newSlotSweep(true)
	s.write(sweepA, "a3", 3)
	s.write(sweepB, "b2", 2)
	s.write(sweepC, "other", 4)
	s.times[sweepC] = time.Unix(4, 0)
	s.d.announceOnline(t.Context())
	s.drain(t)

	s.write(sweepA, "a1", 1)
	s.d.reconcile(t.Context())
	s.onRead = func(path string) {
		if path == sweepC {
			s.d.reconcile(t.Context())
		}
	}
	s.step(t)
	s.step(t)
	if !slices.Equal(s.confirmed, []string{"other", "a3", "b2"}) {
		t.Fatalf("waiting winner overtaken: %v", s.confirmed)
	}
}
