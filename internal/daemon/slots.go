package daemon

import (
	"maps"
	"slices"
	"strings"
	"time"
)

// Caller holds d.mu for the stamps and queue.mu for the jobs.
func (queue *fileQueue) pruneInventory(game string, stamps map[string][32]byte) {
	maps.DeleteFunc(queue.jobs, func(_ gamePath, job fileJob) bool {
		_, present := stamps[job.path]
		if job.game == game && !present {
			queue.order.Remove(job.position)
			return true
		}
		return false
	})
}

// Caller holds only queue.mu while sorting.
func (queue *fileQueue) enqueueInventory(batch *scanBatch) {
	jobs := batch.jobs
	if len(jobs) == 0 {
		return
	}
	// Idle checks of coarse stamps go behind waiting work. Re-ranking on
	// every poll lets a slow read overtake the same waiting job forever.
	if batch.rerank {
		jobs = queue.mergeInventory(batch)
	}
	rankInventory(jobs)
	for _, job := range jobs {
		if _, waiting := queue.jobs[job.key()]; !waiting {
			queue.appendJob(job)
		}
	}
	queue.signal()
}

// Rank by current file time or newest matching directory member.
func rankInventory(jobs []fileJob) {
	slices.SortFunc(jobs, func(a, b fileJob) int {
		return compareSlots(a.path, a.modified, b.path, b.modified)
	})
}

func compareSlots(a string, aTime time.Time, b string, bTime time.Time) int {
	if cmp := bTime.Compare(aTime); cmp != 0 {
		return cmp
	}
	return strings.Compare(a, b)
}

// A partial sweep can change the priority of either slot. Merge it
// with the outstanding inventory before the worker takes another job.
// The caller holds queue.mu until the sorted jobs are back in the queue.
func (queue *fileQueue) mergeInventory(batch *scanBatch) []fileJob {
	jobs := batch.jobs
	for i, job := range jobs {
		if prior, ok := queue.jobs[job.key()]; ok {
			jobs[i].entered = prior.entered
			jobs[i].quiet = job.quiet && prior.quiet
			queue.order.Remove(prior.position)
			delete(queue.jobs, job.key())
		}
	}
	for key, prior := range queue.jobs {
		if key.game == batch.id && prior.generation == batch.state.generation {
			// Live events and retries carry no timestamp of their own.
			if modified, ok := batch.skipped[key.path]; ok {
				prior.modified = modified
			}
			jobs = append(jobs, prior)
			queue.order.Remove(prior.position)
			delete(queue.jobs, key)
		}
	}
	return jobs
}

// Refresh existing owners before comparing the first candidate, even when
// an owner's clock moved backwards since the last inventory. Caller holds d.mu.
func (d *Daemon) refreshOwners(batch *scanBatch) {
	for _, job := range batch.jobs {
		key, ok := d.ownedSave[job.key()]
		if !ok || job.modified.IsZero() {
			continue
		}
		owner := d.owners[key]
		if owner.gameID == job.game && owner.generation == job.generation && !batch.predates(owner) {
			owner.modified = job.modified
		}
	}

	// A previously losing slot can win without its own stamp changing.
	// Leave failed inputs on their existing retry schedule.
	for path, modified := range batch.skipped {
		key := gamePath{batch.id, path}
		if d.pending[key] != nil {
			continue
		}
		owner := d.owners[d.slotIdentity(key)]
		if owner != nil && owner.olderThan(path, modified) {
			batch.addJob(path, modified)
		}
	}
}

func (d *Daemon) slotIdentity(path gamePath) saveKey {
	name := d.lastKnownSaveNames[path]
	if name == "" {
		name = unknownSaveName
	}
	return saveKey{canonicalGame(path.game), name}
}

// A live restore can precede the sweep that will rank it against other
// slots. Force that sweep to include the owner even if its stamp reverted
// to the previous inventory. Caller holds d.mu.
func (d *Daemon) deferSlotRestore(scan *saveScan, key saveKey) bool {
	stamps := d.monitoring[scan.gameID].stamps
	for path := range stamps {
		other := gamePath{scan.gameID, path}
		if path != scan.path && d.pending[other] == nil && d.slotIdentity(other) == key {
			delete(stamps, scan.path)
			return true
		}
	}
	return false
}
