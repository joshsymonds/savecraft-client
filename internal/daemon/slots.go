package daemon

import (
	"maps"
	"slices"
	"strings"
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
func (queue *fileQueue) enqueueInventory(jobs []fileJob) {
	if len(jobs) == 0 {
		return
	}
	jobs = queue.mergeInventory(jobs, jobs[0].game, jobs[0].generation)
	rankInventory(jobs)
	for _, job := range jobs {
		queue.appendJob(job)
	}
	queue.signal()
}

// Rank by current file time or newest matching directory member.
func rankInventory(jobs []fileJob) {
	slices.SortFunc(jobs, func(a, b fileJob) int {
		if cmp := b.modified.Compare(a.modified); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.path, b.path)
	})
}

// A partial sweep can change the priority of either slot. Merge it
// with the outstanding inventory before the worker takes another job.
// The caller holds queue.mu until the sorted jobs are back in the queue.
func (queue *fileQueue) mergeInventory(jobs []fileJob, game string, generation uint64) []fileJob {
	for i, job := range jobs {
		if prior, ok := queue.jobs[job.key()]; ok {
			jobs[i].quiet = job.quiet && prior.quiet
			queue.order.Remove(prior.position)
			delete(queue.jobs, job.key())
		}
	}
	for key, prior := range queue.jobs {
		if key.game == game && prior.generation == generation {
			jobs = append(jobs, prior)
			queue.order.Remove(prior.position)
			delete(queue.jobs, key)
		}
	}
	return jobs
}

// Refresh existing owners before comparing the first candidate, even when
// an owner's clock moved backwards since the last inventory. Caller holds d.mu.
func (d *Daemon) refreshOwners(jobs []fileJob) {
	for _, job := range jobs {
		if key, ok := d.ownedSave[job.key()]; ok && !job.modified.IsZero() {
			if owner := d.owners[key]; owner.gameID == job.game && owner.generation == job.generation {
				owner.modified = job.modified
			}
		}
	}
}
