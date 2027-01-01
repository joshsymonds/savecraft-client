package daemon

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

func TestFileQueueReload(t *testing.T) {
	f := newSyncFixture("d2r")
	q := &fileQueue{jobs: make(map[gamePath]fileJob)}
	f.d.work = q
	f.event(t)
	old := q.jobs[f.key()]
	f.d.handlePluginReload(t.Context(), f.game)
	f.d.queueFile(t.Context(), old, nil)
	f.d.reconcile(t.Context())
	job := q.pop()
	if job.generation == old.generation || !job.quiet || q.order.Len() != 0 {
		t.Fatal("stale notice interfered with the new inventory")
	}
	f.d.processFile(t.Context(), job)
	f.persist(t, 0, true)
}

func TestFileQueueUnenroll(t *testing.T) {
	f := newSyncFixture("d2r")
	d := f.d
	d.allowedSaveRoots = testAllSaveRoots()
	q := &fileQueue{jobs: make(map[gamePath]fileJob)}
	d.work = q
	cfg := d.cfg.Games[f.game]
	for i := range maxUnscanned {
		name := fmt.Sprintf("%d.d2s", i)
		f.fs.dirs[cfg.SavePath] = append(f.fs.dirs[cfg.SavePath], name)
		f.fs.files[cfg.SavePath+"/"+name] = []byte("save")
	}
	d.scanGame(t.Context(), f.game, cfg, false)
	active := q.pop()
	if len(q.jobs) != maxUnscanned {
		t.Fatal("missing initial inventory")
	}
	const root = "/saves/other"
	f.fs.dirs[root] = nil
	d.handleConfigUpdate(t.Context(), &pb.ConfigUpdate{Games: map[string]*pb.GameConfig{
		f.game: {Enabled: false}, "other": {Enabled: true, SavePath: root},
	}})
	const path = root + "/new.sav"
	f.fs.files[path] = []byte("new")
	d.handleFileEvent(t.Context(), FileEvent{Path: path, Op: FileModify})
	d.processFile(t.Context(), active)
	if q.overflow || len(q.jobs) != 1 || q.order.Len() != 1 || q.pop().path != path || f.fs.readFileCount != 0 {
		t.Fatalf("retired inventory blocked new save, overflow=%v jobs=%d", q.overflow, len(q.jobs))
	}
}

func TestActiveRetryCoalescesOnlyTimer(t *testing.T) {
	for _, failure := range []bool{false, true} {
		t.Run(fmt.Sprintf("readFailure=%v", failure), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSyncFixture("d2r")
				if failure {
					f.fs.readErrs = map[string]error{f.path: fs.ErrPermission}
				}
				f.event(t)
				if !failure {
					f.d.handlePushSaveResult(t.Context(), &pb.PushSaveResult{
						GameId: f.game, PushId: f.push(t, 0).PushId, Error: pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE,
					})
				}
				q := &fileQueue{jobs: make(map[gamePath]fileJob)}
				f.d.work = q
				f.tick(t, time.Second)
				job := q.pop()
				if job.path != f.path {
					t.Fatal("missing retry")
				}
				// A second tick during the read still sees the old due time.
				f.tick(t, time.Second)
				f.d.processFile(t.Context(), job)
				f.tick(t, time.Second)
				if q.order.Len() != 0 {
					t.Error("duplicate read queued before backoff or ACK deadline")
				}
				if failure {
					if f.fs.readFileCount != 6 || f.d.pending[f.key()].scan.parseRetries != 2 {
						t.Fatal("unexpected retry budget")
					}
				} else {
					f.persist(t, 1, true)
				}
			})
		})
	}
}

func TestFileQueueEditDuringRead(t *testing.T) {
	f := newSyncFixture("d2r")
	q := &fileQueue{jobs: make(map[gamePath]fileJob)}
	f.d.work = q
	f.event(t)
	active := q.pop()
	f.edit("B")
	f.event(t)
	if next := q.jobs[f.key()]; active.path != f.path || next.path != f.path || next.quiet {
		t.Fatal("edit during active read lost")
	}
}

type stalledListing struct {
	*fakeFS
	skip             int
	started, release chan struct{}
}

func (s *stalledListing) ReadDir(path string) ([]fs.DirEntry, error) {
	if path == filepath.FromSlash(palworldSaveDir) {
		if s.skip == 0 {
			close(s.started)
			<-s.release
		}
		s.skip--
	}
	return s.fakeFS.ReadDir(path)
}

func TestFileWorkerShutdownDuringListing(t *testing.T) {
	for skip, stage := range []string{"initial", "verification"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSyncFixture("palworld")
				tree := &stalledListing{f.fs, skip, make(chan struct{}), make(chan struct{})}
				f.d.fs = tree
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- f.d.eventLoop(ctx) }()
				synctest.Wait()
				f.event(t)
				synctest.Wait()
				select {
				case <-tree.started:
				default:
					t.Fatal("worker did not reach directory listing")
				}
				cancel()
				synctest.Wait()
				select {
				case err := <-done:
					if err != nil || countEventType(f.ws, "sourceOffline") != 1 {
						t.Errorf("shutdown: %v %v", err, f.ws.sentEventTypes())
					}
				default:
					t.Error("directory walk blocked shutdown")
				}
				before := len(f.fs.readDirCalls)
				close(tree.release)
				synctest.Wait()
				if !slices.Equal(f.fs.readDirCalls[before:], []string{f.path}) || len(f.runner.calls) > 0 {
					t.Fatalf("continued after shutdown: %v", f.fs.readDirCalls)
				}
			})
		})
	}
}
