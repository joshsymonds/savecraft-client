package daemon

import (
	"time"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

// Sample existing ledgers without copying keys or waiting for queued work.
// If a ledger exceeds the sampling budget, omit the group rather than
// reporting a truncated count or a misleading minimum age.
const healthWorkLimit = 8192

type workHealth struct {
	known                     bool
	pending, retrying, failed uint32
	oldest                    time.Time
}

func (work *workHealth) add(start time.Time, retry bool) {
	if work.pending == 0 || start.Before(work.oldest) {
		work.oldest = start
	}
	work.pending++
	if retry {
		work.retrying++
	}
}

func (item *pendingSave) parked() bool {
	return item.due.IsZero() && item.id == ""
}

// Caller holds d.mu. Outstanding deliveries take precedence over overlapping
// scans and jobs. A parked input can coexist with a fresh edit at that path.
func (d *Daemon) workHealth() workHealth {
	n := len(d.pending) + len(d.scans)
	if n > healthWorkLimit {
		return workHealth{}
	}
	work := workHealth{known: true}
	if queue := d.work; queue != nil {
		if !queue.mu.TryLock() {
			return workHealth{}
		}
		defer queue.mu.Unlock()
		if n+len(queue.jobs) > healthWorkLimit {
			return workHealth{}
		}
		d.countJobs(&work, queue)
	}
	for key, scan := range d.scans {
		if item := d.pending[key]; item == nil || item.parked() && item.scan != scan && item.readRetry != scan {
			work.add(scan.entered, scan.retrying())
		}
	}
	for _, item := range d.pending {
		if item.parked() {
			work.failed++
			continue
		}
		if item.readRetry != nil && item.resumeDue.IsZero() {
			// A parked or already acknowledged upload does not age a later read.
			work.add(item.readRetry.entered, true)
		} else {
			work.add(item.scan.entered, item.readRetry != nil || item.scan.retrying())
		}
	}
	return work
}

func (d *Daemon) countJobs(work *workHealth, queue *fileQueue) {
	count := func(job fileJob) {
		key := job.key()
		item := d.pending[key]
		if job.path != "" && (item == nil || item.parked()) && d.scans[key] == nil &&
			d.pluginGenerations[job.game] == job.generation {
			work.add(job.entered, false)
		}
	}
	count(queue.active)
	for key, job := range queue.jobs {
		if key != queue.active.key() || job.generation != queue.active.generation {
			count(job)
		}
	}
}

func (s *saveScan) retrying() bool {
	return s.uploadRetry != 0 || s.parseRetry || s.readRetried || s.parseRetries > 0 || s.retries > 0
}

func (d *Daemon) watchHealth() (pb.HealthWatchState, uint32) {
	if len(d.cfg.Games) > healthWorkLimit || d.waitingForConfig() {
		return 0, 0
	}
	var requested, watched uint32
	var partial, fallback bool
	for game, cfg := range d.cfg.Games {
		if !cfg.Enabled {
			continue
		}
		requested++
		state, seen := d.monitoring[game]
		if !seen && !d.unready[game] {
			return 0, 0
		}
		if state.watched > 0 {
			watched++
		}
		fallback = fallback || state.fallback
		partial = partial || state.problem != ""
	}
	switch {
	case requested == 0:
		return pb.HealthWatchState_HEALTH_WATCH_STATE_IDLE, 0
	case watched == 0 && !fallback:
		return pb.HealthWatchState_HEALTH_WATCH_STATE_FAILED, 0
	case partial || watched != requested:
		return pb.HealthWatchState_HEALTH_WATCH_STATE_DEGRADED, watched
	default:
		return pb.HealthWatchState_HEALTH_WATCH_STATE_ACTIVE, watched
	}
}
