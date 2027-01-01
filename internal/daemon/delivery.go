package daemon

import (
	"context"
	"iter"
	"maps"
)

// One ledger per daemon/source. Account changes discard the entire ledger.
// A file path identifies an observation, never a storage destination.
type saveKey struct{ game, name string }

// Each local observation belongs to a configured game. Two plugins may
// watch the same file while producing independent logical saves.
type gamePath struct{ game, path string }

func (scan *saveScan) key() gamePath { return gamePath{scan.gameID, scan.path} }
func (job fileJob) key() gamePath    { return gamePath{job.game, job.path} }

// A queued replacement blocks delivery just like a missing enrollment,
// but commitEnrollment can still retain a safe path for the same account.
// Caller holds d.mu.
func (d *Daemon) waitingForConfig() bool {
	return d.configPending || d.configQueued
}

// Caller holds d.mu. The transport can replace its socket before the
// event loop receives Connected. Queued work can already see that socket.
func (d *Daemon) deliveryBlocked(session uint64) bool {
	return d.awaitingUnlink || d.linkPending || d.waitingForConfig() ||
		(session != d.linkSocket && (d.sessionLinked || !d.linkExpiry.IsZero()))
}

// Path resolution runs asynchronously. Only the control loop examines
// the queue, including when pairing overtakes one or more full updates.
func (d *Daemon) queuedEnrollment(session uint64) bool {
	for _, cmd := range d.paths {
		if cmd.session == session && cmd.update != nil {
			return true
		}
	}
	return false
}

// Pairing and full config can arrive in either order. Caller holds d.mu.
func (d *Daemon) resumeDelivery(changed bool) bool {
	if d.queuedEnrollment(d.linkSocket) {
		d.configPending, d.configBeforeLink = true, false
	}
	d.linkPending = false
	rescan := changed || d.deferredScan || d.configPending
	if d.configBeforeLink {
		d.configPending, d.configBeforeLink = false, false
	}
	d.deferredScan = false
	return rescan && !d.configPending
}

func (d *Daemon) confirmEnrollment(session uint64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.linkPending {
		// The map is already committed. Remember its origin even if the
		// socket closed during persistence or watch cleanup.
		d.configBeforeLink = true
		return false
	}
	if !d.waitingForConfig() || session != d.socketSession() || d.queuedEnrollment(session) {
		return false
	}
	d.configPending, d.configQueued, d.deferredScan = false, false, false
	return true
}

// resetSession is called with d.mu held. Dropping scans also cancels
// guest results still running for a previous account.
func (d *Daemon) resetSession() {
	// Invalidate queued work as well as scans that have already started.
	for game := range d.cfg.Games {
		d.pluginGenerations[game]++
	}
	if q := d.work; q != nil {
		q.mu.Lock()
		clear(q.jobs)
		q.order.Init()
		q.mu.Unlock()
	}
	clear(d.scans)
	clear(d.attempts)
	clear(d.pending)
	clear(d.owners)
	clear(d.lastSnapshot)
	if d.sessionLinked {
		clear(d.revisions)
	} else {
		// Keep unclaimed disk records for the first identified account only.
		maps.DeleteFunc(d.revisions, func(_ string, r cachedRevision) bool { return r.sessionOnly })
	}
	d.retiredMillis = 0
	clear(d.ownedSave)
	clear(d.removedSaves)
	clear(d.lastKnownSaveNames)
	clear(d.lastPushedSectionHashes)
	d.convertedFor, d.convertedSections = nil, nil
	clear(d.parseFailures)
}

func (d *Daemon) rescanSession(ctx context.Context) {
	d.mu.RLock()
	games := map[string]GameConfig{}
	for game := range d.monitoring {
		games[game] = d.cfg.Games[game]
	}
	// Include admitted games whose first walk lost its generation
	// before publishing coverage, even if the walk has already exited.
	if q := d.sweeps; q != nil {
		for game := range q.initial {
			games[game] = d.cfg.Games[game]
		}
	}
	d.mu.RUnlock()
	for game, cfg := range games {
		if cfg.Enabled {
			d.scanGame(ctx, game, cfg, true)
		}
	}
}

// Caller holds d.mu.
func (d *Daemon) invalidateGame(game string) {
	d.invalidateParser(game)
	maps.DeleteFunc(d.revisions, func(_ string, r cachedRevision) bool { return r.Game == game })
}

// Publishing a parser retires live scans and their owners even on a cache
// hit. Recheck outstanding revisions just as on a cold start. Only a matching
// account, input and parsed snapshot can reuse the timestamp. Caller holds d.mu.
func (d *Daemon) invalidateParser(game string) {
	d.pluginGenerations[game]++
	if q := d.work; q != nil {
		q.mu.Lock()
		q.pruneInventory(game, nil)
		q.mu.Unlock()
	}
	if d.convertedFor != nil && d.convertedFor.gameID == game {
		d.convertedFor, d.convertedSections = nil, nil
	}
	// A reload must not make a rejected or unconfirmed snapshot look
	// newer. Leave these slots eligible for pruning by the next inventory.
	outstanding := make(map[string]cachedRevision)
	for slot, record := range d.revisions {
		if record.Game == game {
			record.live = false
			outstanding[slot] = record
		}
	}
	d.forgetMatching(func(key gamePath) bool { return key.game == game })
	maps.Copy(d.revisions, outstanding)
}

// Restore sends a full ConfigUpdate, possibly identical to the last one.
// Allow one new observation of each eligible removed save. A second
// SAVE_REMOVED parks it again until another server configuration arrives.
func (d *Daemon) reconsiderRemoved(game string, cfg GameConfig) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	canonical := canonicalGame(game)
	released := make(map[saveKey]bool)
	for key, file := range d.removedSaves {
		if key.game != canonical || isExcludedSave(file, cfg.ExcludeSaves) ||
			isExcludedSave(key.name, cfg.ExcludeSaves) {
			continue
		}
		released[key] = true
		delete(d.removedSaves, key)
	}
	if len(released) == 0 {
		return false
	}
	// An edit or a rotating slot may have parked a different path for
	// the same identity. Preserve all unrelated attempts and confirmations.
	for path, p := range d.pending {
		if p.rejected && p.candidate != nil && released[saveKey{canonicalGame(path.game), p.candidate.saveName}] {
			d.forgetPending(path)
		}
	}
	return true
}

// Caller holds d.mu. Include names left behind by rotated slots whose
// confirmed inputs and pending attempts have already been retired.
func (d *Daemon) forgetMatching(match func(gamePath) bool) {
	for _, keys := range []iter.Seq[gamePath]{
		maps.Keys(d.scans), maps.Keys(d.pending), maps.Keys(d.ownedSave),
		maps.Keys(d.lastPushedSectionHashes), maps.Keys(d.lastKnownSaveNames), maps.Keys(d.parseFailures),
	} {
		for key := range keys {
			if match(key) {
				d.forgetSave(key)
			}
		}
	}
}

func (d *Daemon) deliveryStatus() DeliveryStatus {
	status := DeliveryStatus{ConfigPending: d.waitingForConfig() && !d.configBeforeLink}
	// Count each game and path once across queue, reader/parser and receipt tracking.
	// A pending attempt keeps its retry or failure status until replaced.
	for path := range d.scans {
		if d.pending[path] == nil {
			status.Pending++
		}
	}
	if queue := d.work; queue != nil {
		queue.mu.Lock()
		count := func(job fileJob) {
			if d.pending[job.key()] == nil && d.scans[job.key()] == nil &&
				d.pluginGenerations[job.game] == job.generation {
				status.Pending++
			}
		}
		for _, job := range queue.jobs {
			count(job)
		}
		if job := queue.active; job.path != "" {
			if _, queued := queue.jobs[job.key()]; !queued {
				count(job)
			}
		}
		queue.mu.Unlock()
	}
	for _, pending := range d.pending {
		status.countAttempt(pending)
	}
	return status
}

func (status *DeliveryStatus) countAttempt(pending *pendingSave) {
	switch {
	case pending.problem != "":
		status.Failed++
		if pending.problem > status.Problem {
			status.Problem = pending.problem
		}
	case pending.id == "" && pending.due.IsZero():
		status.Failed++
		if status.Problem == "" {
			status.Problem = "rescan or reconnect to retry"
		}
	case pending.scan.retries > 0 || pending.scan.parseRetries > 0:
		status.Retrying++
	default:
		status.Pending++
	}
}

func sameConfig(a, b GameConfig) bool {
	return a.Enabled == b.Enabled && a.SavePath == b.SavePath && sameFilters(a, b)
}
