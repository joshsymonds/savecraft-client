package daemon

import (
	"context"
	"io/fs"
	"path/filepath"
	"testing"
	"testing/synctest"
)

// Simulate a mounted volume stalled in a single call, including a read
// that still owns and writes its destination after cancellation.
type stalledSaveIO struct {
	*fakeFS
	stage            string
	member           string
	skip             int
	started, release chan struct{}
	calls            int
}

func (s *stalledSaveIO) block(stage, path string) {
	s.calls++
	if stage != s.stage || (stage != "resolve" && path != s.member) {
		return
	}
	s.skip--
	if s.skip == -1 {
		close(s.started)
		<-s.release
	}
}

func (s *stalledSaveIO) EvalSymlinks(path string) (string, error) {
	s.block("resolve", path)
	return s.fakeFS.EvalSymlinks(path)
}

func (s *stalledSaveIO) Stat(path string) (fs.FileInfo, error) {
	s.block("stat", path)
	return s.fakeFS.Stat(path)
}

func (s *stalledSaveIO) ReadSave(ctx context.Context, path string, dst []byte, allowed func(string) bool) error {
	s.block("read", path)
	return s.fakeFS.ReadSave(ctx, path, dst, allowed)
}

func TestFileWorkerShutdownDuringSaveIO(t *testing.T) {
	for _, tc := range []struct {
		name, game, stage string
		skip              int
	}{
		{"resolution", "d2r", "resolve", 0},
		{"missingRootCheck", "d2r", "stat", 0},
		{"initialStamps", "palworld", "stat", 0},
		{"planning", "palworld", "stat", 1},
		{"verificationStamps", "palworld", "stat", 2},
		{"plainSize", "d2r", "stat", 1},
		{"plainRead", "d2r", "read", 0},
		{"memberRead", "palworld", "read", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSyncFixture(tc.game)
				if tc.name == "missingRootCheck" {
					delete(f.fs.dirs, filepath.Dir(f.path))
				}
				volume := &stalledSaveIO{
					fakeFS: f.fs, member: f.member, stage: tc.stage, skip: tc.skip,
					started: make(chan struct{}), release: make(chan struct{}),
				}
				f.d.fs = volume
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- f.d.eventLoop(ctx) }()
				synctest.Wait()
				f.event(t)
				synctest.Wait()
				select {
				case <-volume.started:
				default:
					t.Fatal("worker did not reach stalled call")
				}
				before := volume.calls
				cancel()
				synctest.Wait()
				select {
				case err := <-done:
					if err != nil || countEventType(f.ws, "sourceOffline") != 1 {
						t.Errorf("shutdown: %v %v", err, f.ws.sentEventTypes())
					}
				default:
					t.Error("file I/O blocked shutdown")
				}
				close(volume.release)
				synctest.Wait()
				if volume.calls != before || len(f.runner.calls) != 0 || len(f.d.pending) != 0 {
					t.Fatalf("continued after cancellation: %d extra calls, %d parses, %d pending",
						volume.calls-before, len(f.runner.calls), len(f.d.pending))
				}
			})
		})
	}
}

type timedOutRunner struct {
	status func(string)
}

func (r *timedOutRunner) Run(_ context.Context, _, _ string, _ []byte, status func(string)) (*GameState, error) {
	r.status = status
	return nil, context.DeadlineExceeded
}

func TestNoLateStatusAfterParseTimeout(t *testing.T) {
	f := newSyncFixture("d2r")
	runner := &timedOutRunner{}
	f.d.runner = runner
	scan := f.d.beginScan(f.game, f.path, false)
	defer f.d.endScan(scan)
	f.d.runScan(t.Context(), scan, filepath.Base(f.path), nil, false)
	// The scan is still current until its caller retires it.
	runner.status("late progress")
	if countEventType(f.ws, "parseFailed") != 1 || countEventType(f.ws, "pluginStatus") != 0 {
		t.Fatalf("unexpected events: %v", f.ws.sentEventTypes())
	}
}
