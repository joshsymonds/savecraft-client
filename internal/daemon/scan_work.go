package daemon

import (
	"context"
	"maps"
	"slices"
	"time"
)

// The sweep worker owns native registration changes. The control loop only
// updates logical ownership and records requests under d.mu. A stalled walk
// costs one worker and at most one follow-up per enrolled game.
type scanQueue struct {
	wake     chan struct{}
	requests map[string]scanRequest
	orphaned map[string]bool
	initial  map[string]bool
}

type scanRequest struct {
	cfg                GameConfig
	quiet, reset, poll bool
	session            uint64
}

func (d *Daemon) startSweeps(ctx context.Context) {
	queue := &scanQueue{
		wake:     make(chan struct{}, 1),
		requests: make(map[string]scanRequest),
		orphaned: make(map[string]bool),
		initial:  make(map[string]bool),
	}
	d.mu.Lock()
	d.sweeps = queue
	d.mu.Unlock()
	go d.sweepLoop(ctx, queue)
}

func (queue *scanQueue) signal() {
	select {
	case queue.wake <- struct{}{}:
	default:
	}
}

func (d *Daemon) requestScan(ctx context.Context, id string, req scanRequest) {
	d.mu.Lock()
	queue := d.sweeps
	if ctx.Err() != nil || req.session != d.socketSession() || !req.cfg.Enabled ||
		!sameConfig(d.cfg.Games[id], req.cfg) {
		d.mu.Unlock()
		return
	}
	if queue == nil {
		d.mu.Unlock()
		d.scan(ctx, id, req)
		return
	}
	if prev, ok := queue.requests[id]; ok && prev.session == req.session {
		req.quiet = req.quiet && prev.quiet
		req.reset = req.reset || prev.reset
	}
	if _, known := d.monitoring[id]; !known {
		queue.initial[id] = true
	}
	queue.requests[id] = req
	queue.signal()
	d.mu.Unlock()
}

// Shutdown cancels publication without waiting for a blocked OS call.
func (d *Daemon) sweepLoop(ctx context.Context, queue *scanQueue) {
	ticker := time.NewTicker(reconcileInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.reconcile(ctx)
		case <-queue.wake:
			d.drainScans(ctx, queue)
		}
	}
}

func (d *Daemon) drainScans(ctx context.Context, queue *scanQueue) {
	d.mu.Lock()
	orphaned := queue.orphaned
	ids := slices.Collect(maps.Keys(queue.requests))
	queue.orphaned = make(map[string]bool)
	d.mu.Unlock()

	for root := range orphaned {
		d.mu.RLock()
		unused := len(d.watchedDirs[root]) == 0
		d.mu.RUnlock()
		if unused {
			d.dropWatch(ctx, root)
		}
	}
	// Take requests individually so a delayed game can still be
	// coalesced or unenrolled while another game is walking.
	for _, id := range ids {
		d.mu.Lock()
		req, ok := queue.requests[id]
		if !ok {
			d.mu.Unlock()
			continue
		}
		delete(queue.requests, id)
		d.mu.Unlock()
		d.scan(ctx, id, req)
	}
}
