package daemon

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

// There is one payload reader/parser. Pending entries contain names only,
// one per enrolled save plus a bounded number of new paths between scans.
const maxUnscanned = 256

type fileJob struct {
	entered    time.Time
	game, path string
	position   *list.Element
	modified   time.Time
	generation uint64
	quiet      bool
	directory  bool
	members    []string
	exclude    []string
}

type fileQueue struct {
	mu       sync.Mutex
	order    list.List
	jobs     map[gamePath]fileJob
	active   fileJob // single worker, including archive enumeration before beginScan
	wake     chan struct{}
	done     chan struct{}
	overflow bool
}

func (d *Daemon) startFileWorker(ctx context.Context) *fileQueue {
	queue := &fileQueue{jobs: make(map[gamePath]fileJob), wake: make(chan struct{}, 1), done: make(chan struct{})}
	d.mu.Lock()
	d.work = queue
	d.mu.Unlock()
	go func() {
		defer close(queue.done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-queue.wake:
			}
			for ctx.Err() == nil {
				job := queue.pop()
				if job.path == "" {
					break
				}
				d.processFile(ctx, job)
			}
		}
	}()
	return queue
}

func (queue *fileQueue) pop() fileJob {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	front := queue.order.Front()
	if front == nil {
		return fileJob{}
	}
	path, ok := queue.order.Remove(front).(gamePath)
	if !ok {
		// Request a fresh inventory if the queue entry cannot be identified.
		queue.overflow = true
		return fileJob{}
	}
	job := queue.jobs[path]
	delete(queue.jobs, path)
	queue.active = job
	return job
}

func (d *Daemon) queueFile(ctx context.Context, job fileJob, retry *pendingSave) {
	// Keep generation validation and admission ordered with invalidation
	// and inventory publication. Both take d.mu before queue.mu.
	d.mu.RLock()
	if job.generation != d.pluginGenerations[job.game] ||
		(retry != nil && (d.pending[job.key()] != retry || retry.due.IsZero() || retry.due.After(d.now()))) {
		d.mu.RUnlock()
		return
	}
	queue := d.work
	if queue == nil {
		d.mu.RUnlock()
		d.processFile(ctx, job)
		return
	}
	limit := maxUnscanned
	for _, state := range d.monitoring {
		limit += len(state.stamps)
	}
	queue.mu.Lock()
	d.mu.RUnlock()
	defer queue.mu.Unlock()
	// While a read is in progress the old retry remains due. Only timer
	// ticks are redundant here. A live edit still needs a follow-up read.
	if retry != nil && queue.active.key() == job.key() && queue.active.generation == job.generation {
		return
	}
	if prior, ok := queue.jobs[job.key()]; ok {
		// Preserve the newest-first inventory position when coalescing.
		prior.quiet = job.quiet && prior.quiet
		queue.jobs[job.key()] = prior
		return
	}
	if len(queue.jobs) >= limit {
		queue.overflow = true
		return
	}
	queue.appendJob(job)
	queue.signal()
}

func (queue *fileQueue) appendJob(job fileJob) {
	if job.entered.IsZero() {
		job.entered = time.Now()
	}
	job.position = queue.order.PushBack(job.key())
	queue.jobs[job.key()] = job
}

func (queue *fileQueue) signal() {
	select {
	case queue.wake <- struct{}{}:
	default:
	}
}

func (d *Daemon) processFile(ctx context.Context, job fileJob) {
	d.mu.RLock()
	current := d.pluginGenerations[job.game]
	cfg := d.cfg.Games[job.game]
	queue := d.work
	d.mu.RUnlock()
	if queue != nil {
		defer func() {
			queue.mu.Lock()
			if queue.active.position == job.position {
				queue.active = fileJob{}
			}
			queue.mu.Unlock()
		}()
	}
	if current != job.generation || ctx.Err() != nil || !cfg.Enabled ||
		isExcludedSave(filepath.Base(job.path), cfg.ExcludeSaves) ||
		(!job.directory && !d.admits(cfg, filepath.Base(job.path))) {
		return
	}
	root := job.path
	if !job.directory {
		root = filepath.Dir(job.path)
	}
	var rootErr error
	if !waitFileIO(ctx, func() { rootErr = d.checkRootResolution(root) }) {
		return
	}
	if rootErr != nil {
		d.jobFailure(ctx, job, rootErr)
		return
	}
	if job.directory {
		paths, err := d.jobMembers(ctx, job)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			d.jobFailure(ctx, job, err)
			return
		}
		d.dispatchDirectoryUnit(ctx, job, paths)
		return
	}
	scan := d.beginWork(job.game, job.path, false, job.entered)
	d.parseScan(ctx, scan, filepath.Base(job.path), nil, job.quiet, job.generation)
}

// Filesystem calls on a stalled volume can outlive shutdown. The worker
// waits for each phase before starting another. On cancellation the phase
// retains exclusive ownership of its results, including any read buffer.
func waitFileIO(ctx context.Context, work func()) bool {
	if ctx.Err() != nil {
		return false
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		work()
	}()
	select {
	case <-ctx.Done():
		return false
	case <-done:
		return ctx.Err() == nil
	}
}

func (d *Daemon) jobMembers(ctx context.Context, job fileJob) ([]string, error) {
	var paths []string
	var err error
	if !waitFileIO(ctx, func() {
		paths, err = d.listMembers(ctx, job.path, job.members, job.exclude)
	}) {
		return nil, fmt.Errorf("directory walk canceled: %w", ctx.Err())
	}
	return paths, err
}

func (d *Daemon) checkRootResolution(root string) error {
	resolved, err := d.fs.EvalSymlinks(root)
	if err != nil {
		return &operationError{"resolve save root", err}
	}
	if filepath.Clean(root) != filepath.Clean(resolved) && !d.resolvedAllowed(resolved) {
		return fs.ErrPermission
	}
	return nil
}

// Retry transient sharing violations without requiring another write.
// Exhaustion passes to the bounded delivery retry schedule.
func (d *Daemon) retryRead(ctx context.Context, read func() error) error {
	const retryDelay = 50 * time.Millisecond
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return fmt.Errorf("read canceled: %w", ctx.Err())
		}
		if attempt > 0 {
			d.health.retry(pb.HealthCategory_HEALTH_CATEGORY_READ)
		}
		err := read()
		if err == nil || errors.Is(err, fs.ErrNotExist) || errors.Is(err, errArchiveSize) || attempt == 2 {
			return err
		}
		d.health.failure(pb.HealthCategory_HEALTH_CATEGORY_READ)
		select {
		case <-ctx.Done():
			return fmt.Errorf("read canceled: %w", ctx.Err())
		case <-time.After(retryDelay << attempt):
		}
	}
}

func (d *Daemon) readFailure(ctx context.Context, scan *saveScan, err error) {
	if ctx.Err() != nil || errors.Is(err, fs.ErrNotExist) {
		return
	}
	message := "Save read failed. Check file permissions and retry."
	kind := pb.ParseErrorType_PARSE_ERROR_TYPE_PARSE_ERROR
	if problem := inputProblem(err); problem != "" {
		message = problem
		kind = pb.ParseErrorType_PARSE_ERROR_TYPE_RESOURCE_LIMIT
	}
	d.log.ErrorContext(ctx, "failed to read save", slog.String("game_id", scan.gameID), slog.Any("error", err))
	d.sendScanMessage(ctx, scan, &pb.Message{Payload: &pb.Message_ParseFailed{ParseFailed: &pb.ParseFailed{
		GameId:    scan.gameID,
		FileName:  filepath.Base(scan.path),
		ErrorType: kind, Message: message,
	}}})
}
