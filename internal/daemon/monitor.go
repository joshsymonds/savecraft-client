package daemon

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

const reconcileInterval = 10 * time.Second

// Stamps suppress idle polling work only. Live notifications, overflow
// recovery and explicit rescans always read fresh bytes. A stamp never
// indicates parse or upload success.
type monitorState struct {
	session, generation        uint64
	pendingReport              bool
	path                       string
	info                       pluginmgr.PluginInfo
	stamps                     map[string][32]byte
	watched, monitored, failed int
	problem                    string
	loss                       uint64
	dirty                      bool
	fallback                   bool // readable inventory relying on periodic sweeps
}

func (d *Daemon) admits(cfg GameConfig, name string) bool {
	return (len(cfg.FileExtensions) == 0 || matchesExtension(filepath.Ext(name), cfg.FileExtensions)) &&
		(len(cfg.FilePatterns) == 0 || d.matchesPattern(name, cfg.FilePatterns)) && !isExcludedSave(name, cfg.ExcludeSaves)
}

func (d *Daemon) scanGame(ctx context.Context, id string, cfg GameConfig, quiet bool) {
	d.requestScan(ctx, id, scanRequest{cfg: cfg, quiet: quiet, session: d.socketSession()})
}

func (d *Daemon) scan(ctx context.Context, id string, req scanRequest) {
	cfg := req.cfg
	if ctx.Err() != nil || !cfg.Enabled || cfg.SavePath == "" {
		return
	}
	d.scanMu.Lock()
	defer d.scanMu.Unlock()
	batch, last := d.beginInventory(ctx, id, req)
	if batch == nil {
		return
	}
	// The sweep worker has its own context. Keep every scan report bound
	// to the requesting socket, even if cleanup or transmission stalls.
	ctx = context.WithValue(ctx, commandSession{}, req.session)
	info := d.scanManifest(ctx, id, last.info, req.poll)
	if info.Unit == unitDirectory {
		batch.cfg.ExcludeDirs = append(slices.Clone(cfg.ExcludeDirs), info.ExcludeDirs...)
	}
	batch.state.info = info
	if batch.reportFiles && !batch.state.pendingReport {
		d.sendInventory(
			ctx, id, batch.state,
			&pb.Message{Payload: &pb.Message_ScanStarted{ScanStarted: &pb.ScanStarted{GameId: id, Path: cfg.SavePath}}},
		)
	}

	roots := d.globReporting(cfg.SavePath, batch.cfg.ExcludeDirs, func(err error) { d.scanError(ctx, batch, err) })
	for _, root := range roots {
		if ctx.Err() != nil {
			break
		}
		d.scanRoot(ctx, batch, root)
	}
	if !d.commitCoverage(ctx, batch) {
		for root := range batch.registered {
			if !batch.old[root] {
				d.detach(ctx, root, id)
			}
		}
		return
	}
	d.reportScan(ctx, batch, roots, last)
	if len(batch.jobs) != 0 {
		d.processInline(ctx, batch.jobs)
	}
}

func (d *Daemon) beginInventory(ctx context.Context, id string, req scanRequest) (*scanBatch, monitorState) {
	if req.reset {
		d.lockDelivery()
	} else {
		d.mu.Lock()
	}
	defer d.mu.Unlock()
	last, known := d.monitoring[id]
	if ctx.Err() != nil || req.session != d.socketSession() || !sameConfig(d.cfg.Games[id], req.cfg) ||
		(req.poll && !known) {
		return nil, last
	}
	// Keep receipts eligible until the requested retry window starts.
	if req.reset {
		d.resetPendingLocked(id)
	}
	if last.failed > 0 || last.dirty {
		d.health.retry(pb.HealthCategory_HEALTH_CATEGORY_WATCH)
	}
	prev := maps.Clone(last.stamps)
	// Keep monitoring locally until confirmation. Report the fresh inventory
	// on the first authorized rescan, even when that rescan is quiet.
	reportFiles := !req.quiet || last.pendingReport
	state := monitorState{
		session: req.session, generation: d.pluginGenerations[id],
		loss: last.loss, path: req.cfg.SavePath, stamps: make(map[string][32]byte),
		pendingReport: reportFiles && d.deliveryBlocked(req.session),
	}
	old := d.watchedRootsLocked(id)
	return &scanBatch{
		id: id, cfg: req.cfg, previous: prev, old: old, registered: make(map[string]bool),
		state: state, sequence: d.sequence, reportFiles: reportFiles,
		skipped: make(map[string]time.Time),
		quiet:   req.quiet && (known || len(old) > 0), incremental: req.poll && !last.dirty,
	}, last
}

func (d *Daemon) watchedRootsLocked(id string) map[string]bool {
	old := make(map[string]bool)
	for root, owner := range d.watchedDirs {
		if owner[id] {
			old[root] = true
		}
	}
	return old
}

func (d *Daemon) scanManifest(
	ctx context.Context,
	id string,
	previous pluginmgr.PluginInfo,
	cached bool,
) pluginmgr.PluginInfo {
	if !cached {
		if manifest, ok := d.pluginUnitInfo(ctx, id); ok {
			return manifest
		}
	}
	return previous
}

func (state monitorState) changed(last monitorState) bool {
	return last.dirty || state.problem != last.problem || state.monitored != last.monitored ||
		state.watched != last.watched
}

// scanBatch holds only metadata until the new coverage is ready to publish.
type scanBatch struct {
	id                         string
	cfg                        GameConfig
	state                      monitorState
	previous                   map[string][32]byte
	old, registered            map[string]bool
	sequence                   uint64
	reportFiles                bool
	quiet, incremental, rerank bool
	skipped                    map[string]time.Time
	names                      []string
	valid                      int
	jobs                       []fileJob
}

func (d *Daemon) scanError(ctx context.Context, batch *scanBatch, err error) {
	d.health.failure(pb.HealthCategory_HEALTH_CATEGORY_WATCH)
	batch.state.failed++
	d.log.WarnContext(
		ctx,
		"save directory unavailable",
		slog.String("game_id", batch.id),
		slog.Any("error", err),
	)
}

func (d *Daemon) scanRoot(ctx context.Context, batch *scanBatch, root string) {
	if batch.state.info.Unit == unitDirectory && isExcludedSave(filepath.Base(root), batch.cfg.ExcludeSaves) {
		return
	}
	stat, err := d.fs.Stat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		d.scanError(ctx, batch, err)
		return
	}
	if !stat.IsDir() {
		d.scanError(ctx, batch, errors.New("save path is not a directory"))
		return
	}
	if d.checkRootResolution(root) != nil {
		d.scanError(ctx, batch, errors.New("save directory resolution failed or outside allowed roots"))
		return
	}
	batch.valid++
	// Register before enumeration to close the first-save race. Refresh
	// even for unchanged paths, since a replacement can have a new inode.
	watchErr := d.register(root, batch.id, batch.cfg, batch.state.info)
	if watchErr != nil {
		d.scanError(ctx, batch, watchErr)
	}
	files, err := d.inventory(ctx, root, batch.cfg, batch.state.info)
	if err != nil {
		if watchErr == nil && !batch.old[root] {
			d.detach(ctx, root, batch.id)
		}
		d.scanError(ctx, batch, err)
		return
	}
	if ctx.Err() != nil {
		if watchErr == nil && !batch.old[root] {
			d.detach(ctx, root, batch.id)
		}
		return
	}
	before := len(batch.names)
	d.planFiles(batch, root, files)
	if watchErr == nil {
		batch.registered[root] = true
		batch.state.monitored += len(batch.names) - before
	} else {
		batch.state.fallback = true
	}
}

func (d *Daemon) planFiles(batch *scanBatch, root string, files []string) {
	info := batch.state.info
	directory := info.Unit == unitDirectory
	for _, name := range files {
		path := filepath.Join(root, name)
		members := []string{name}
		if directory {
			path = root
			members = files
		}
		batch.names = append(batch.names, filepath.Base(path))
		stamp, modified, reusable := d.stamp(root, members)
		batch.state.stamps[path] = stamp
		previous, seen := batch.previous[path]
		changed := !batch.incremental || !seen || previous != stamp
		if changed || !reusable && d.needsContentCheck(gamePath{batch.id, path}) {
			batch.rerank = batch.rerank || changed
			batch.addJob(path, modified)
		} else {
			batch.skipped[path] = modified
		}
		if directory {
			return
		}
	}
}

func (batch *scanBatch) addJob(path string, modified time.Time) {
	info := batch.state.info
	batch.jobs = append(batch.jobs, fileJob{
		game: batch.id, path: path, generation: batch.state.generation, quiet: batch.quiet, modified: modified,
		directory: info.Unit == unitDirectory, members: info.Members, exclude: batch.cfg.ExcludeDirs,
	})
}

// Do not let an unchanged, uncertain stamp bypass a scheduled read
// retry or restart an exhausted failure on every sweep.
func (d *Daemon) needsContentCheck(key gamePath) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	p := d.pending[key]
	// A local parser rejection has a digest even without a candidate.
	// Recheck the bytes so replacePending can distinguish a same-tick edit.
	return p == nil || p.candidate != nil || p.rejected && p.scan.input != [32]byte{}
}

func (d *Daemon) dropWatch(ctx context.Context, root string) {
	if err := d.watcher.Remove(root); err != nil {
		d.log.DebugContext(ctx, "remove stale watch", slog.Any("error", err))
	}
}

func (d *Daemon) commitCoverage(ctx context.Context, batch *scanBatch) bool {
	state := &batch.state
	state.watched = len(batch.registered)
	if state.failed > 0 {
		state.problem = "save directory monitoring failed"
		if state.watched > 0 {
			state.problem = "partial save directory monitoring"
		}
	}
	d.mu.Lock()
	if ctx.Err() != nil || state.session != d.socketSession() || state.generation != d.pluginGenerations[batch.id] {
		d.mu.Unlock()
		return false
	}
	var dropped []string
	for root := range batch.old {
		if !batch.registered[root] && d.releaseWatch(root, batch.id) {
			dropped = append(dropped, root)
		}
	}
	for root := range batch.registered {
		if d.watchedDirs[root] == nil {
			d.watchedDirs[root] = map[string]bool{}
		}
		d.watchedDirs[root][batch.id] = true
	}
	d.commitInventory(batch)
	d.refreshOwners(batch)
	// Take the queue lock before exposing the new watch owners. Neither a
	// live event nor the worker can overtake the ranked inventory.
	queue := d.work
	if queue != nil {
		queue.mu.Lock()
		queue.pruneInventory(batch.id, batch.state.stamps)
	}
	d.mu.Unlock()
	if queue != nil {
		queue.enqueueInventory(batch)
		queue.mu.Unlock()
		batch.jobs = nil
	}
	for _, root := range dropped {
		d.dropWatch(ctx, root)
	}
	return true
}

// Caller holds d.mu.
func (d *Daemon) commitInventory(batch *scanBatch) {
	state := &batch.state
	// Carry through any retry invalidated while the sweep was walking.
	current := d.monitoring[batch.id]
	if current.loss != state.loss {
		// A loss reported after this sweep began needs another complete inventory.
		state.loss = current.loss
		state.dirty = true
		state.problem = current.problem
	}
	if state.failed == 0 {
		d.pruneAbsent(batch)
		d.pruneRevisions(batch)
	}
	if batch.incremental {
		for path := range batch.previous {
			if _, ok := current.stamps[path]; !ok {
				delete(state.stamps, path)
			}
		}
	}
	d.monitoring[batch.id] = *state
	if d.sweeps != nil {
		delete(d.sweeps.initial, batch.id)
	}
}

// A live scan can start before this walk but observe the save afterwards.
// Until a read succeeds, only the scan start is available.
func (batch *scanBatch) predates(scan *saveScan) bool {
	return batch.sequence < max(scan.order, scan.observed)
}

// Only a complete inventory proves absence. Parked failures have no retry
// that could discover a missed removal. Keep work that is still live or was
// observed after this inventory began. Caller holds d.mu.
func (d *Daemon) pruneAbsent(batch *scanBatch) {
	d.forgetMatching(func(key gamePath) bool {
		if _, present := batch.state.stamps[key.path]; present || key.game != batch.id || d.scans[key] != nil {
			return false
		}
		if p := d.pending[key]; p != nil && (p.id != "" || !p.due.IsZero() || batch.predates(p.scan)) {
			return false
		}
		if save, ok := d.ownedSave[key]; ok && batch.predates(d.owners[save]) {
			return false
		}
		return true
	})
}

func (d *Daemon) inventory(
	ctx context.Context,
	root string,
	cfg GameConfig,
	info pluginmgr.PluginInfo,
) ([]string, error) {
	if info.Unit == unitDirectory {
		return d.listMembers(ctx, root, info.Members, cfg.ExcludeDirs)
	}
	entries, err := d.fs.ReadDir(root)
	if err != nil {
		return nil, &operationError{"inventory", err}
	}
	return d.filterSaveFiles(entries, cfg.FileExtensions, cfg.FilePatterns, cfg.ExcludeSaves), nil
}

func (d *Daemon) stamp(root string, files []string) ([32]byte, time.Time, bool) {
	reusable := true
	var modified time.Time
	hash := sha256.New()
	for _, name := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		stat, err := d.fs.Stat(path)
		if err != nil {
			reusable = false
			fmt.Fprintf(hash, "%q missing\n", name)
			continue
		}
		if stat.ModTime().After(modified) {
			modified = stat.ModTime()
		}
		stamp, ok := observationStamp(path, stat)
		// The inventory must never elide a check the reader would require.
		reusable = reusable && ok && reusableStamps(map[string]fileStamp{name: stamp})
		fmt.Fprintf(
			hash,
			"%q %d %d %d %d %d\n",
			name,
			stat.Size(),
			stat.ModTime().UnixNano(),
			stamp.device,
			stamp.inode,
			stamp.changed.UnixNano(),
		)
	}
	var sum [32]byte
	hash.Sum(sum[:0])
	return sum, modified, reusable
}

func wireCount(n int) int32 {
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	if n < 0 {
		return 0
	}
	return int32(n)
}

// Native cleanup and compression can both outlive the enrollment.
func (d *Daemon) sendInventory(ctx context.Context, id string, state monitorState, msg *pb.Message) {
	d.sendDeliveryNotice(ctx, id, state.session, msg, func() bool {
		return d.pluginGenerations[id] == state.generation
	})
}

func (d *Daemon) reportScan(ctx context.Context, batch *scanBatch, roots []string, last monitorState) {
	id, state, names := batch.id, batch.state, batch.names
	if state.pendingReport || (!batch.reportFiles && batch.quiet && !state.changed(last)) {
		return
	}
	if batch.valid > 0 && batch.reportFiles {
		d.sendInventory(
			ctx, id, state,
			&pb.Message{
				Payload: &pb.Message_ScanCompleted{
					ScanCompleted: &pb.ScanCompleted{
						GameId:     id,
						Path:       state.path,
						FilesFound: wireCount(len(names)),
						FileNames:  names,
					},
				},
			},
		)
	}
	if batch.valid == 0 && state.problem == "" {
		d.sendInventory(
			ctx, id, state,
			&pb.Message{
				Payload: &pb.Message_GameNotFound{GameNotFound: &pb.GameNotFound{GameId: id, PathsChecked: roots}},
			},
		)
		return
	}
	if len(names) > 0 && batch.reportFiles {
		d.sendInventory(
			ctx, id, state,
			&pb.Message{
				Payload: &pb.Message_GameDetected{
					GameDetected: &pb.GameDetected{GameId: id, Path: state.path, SaveCount: wireCount(len(names))},
				},
			},
		)
	}
	if state.watched > 0 {
		d.sendInventory(
			ctx, id, state,
			&pb.Message{
				Payload: &pb.Message_Watching{
					Watching: &pb.Watching{GameId: id, Path: state.path, FilesMonitored: wireCount(state.monitored)},
				},
			},
		)
	}
	if state.problem != "" || last.problem != "" {
		d.sendCoverage(ctx, id, state)
	}
}

func (d *Daemon) sendCoverage(ctx context.Context, id string, state monitorState) {
	d.sendInventory(ctx, id, state, &pb.Message{Payload: &pb.Message_ConfigResult{ConfigResult: &pb.ConfigResult{
		Results: map[string]*pb.GameConfigResult{
			id: {ResolvedPath: state.path, Success: state.problem == "", Error: state.problem},
		},
	}}})
}

func (d *Daemon) coverageResult(id string, result configGameResult) configGameResult {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if state, ok := d.monitoring[id]; ok && state.problem != "" {
		result.Success = false
		result.Error = state.problem
	}
	return result
}

func (d *Daemon) watchFailure(ctx context.Context, err error) {
	d.health.failure(pb.HealthCategory_HEALTH_CATEGORY_WATCH)
	d.log.WarnContext(ctx, "watch events lost, reconciliation scheduled", slog.Any("error", err))
	d.mu.Lock()
	changed := map[string]monitorState{}
	for id, state := range d.monitoring {
		state.loss++
		if state.dirty {
			d.monitoring[id] = state
			continue
		}
		state.dirty = true
		state.problem = "watch events lost, reconciling"
		changed[id] = state
		d.monitoring[id] = state
	}
	d.mu.Unlock()
	for id, state := range changed {
		d.sendCoverage(ctx, id, state)
	}
}

// Only scan games already admitted through plugin preparation. This also
// retries missing roots and zero-coverage games without requiring reconnect.
func (d *Daemon) reconcile(ctx context.Context) {
	d.mu.RLock()
	queue := d.work
	games := map[string]GameConfig{}
	for id := range d.monitoring {
		if cfg, ok := d.cfg.Games[id]; ok && cfg.Enabled {
			games[id] = cfg
		}
	}
	d.mu.RUnlock()
	if queue != nil {
		queue.mu.Lock()
		lost := queue.overflow
		queue.overflow = false
		queue.mu.Unlock()
		if lost {
			d.watchFailure(ctx, errors.New("file queue full"))
		}
	}
	for id, cfg := range games {
		if ctx.Err() != nil {
			return
		}
		d.scan(ctx, id, scanRequest{cfg: cfg, quiet: true, poll: true, session: d.socketSession()})
	}
}

func (d *Daemon) handleFileEvent(ctx context.Context, ev FileEvent) {
	if ev.Op == FileRemove {
		d.lockDelivery()
	} else {
		d.mu.Lock()
	}
	owners, root := d.watchedDirs[ev.Path]
	if !root {
		owners = d.watchedDirs[filepath.Dir(ev.Path)]
	}
	games := slices.Collect(maps.Keys(owners))
	if ev.Op == FileRemove {
		if root || len(games) == 0 {
			// A replacement directory can reuse child names. A late remove
			// can also arrive after its watch was detached.
			d.forgetMatching(func(key gamePath) bool {
				return key.path == ev.Path || root && filepath.Dir(key.path) == ev.Path
			})
		} else {
			for _, id := range games {
				d.forgetSave(gamePath{id, ev.Path})
				delete(d.monitoring[id].stamps, ev.Path)
			}
		}
	}
	d.mu.Unlock()
	d.deliverEvent(ctx, ev, games, root)
}

func (d *Daemon) deliverEvent(ctx context.Context, ev FileEvent, games []string, root bool) {
	var changes map[string]bool
	// Consume even during the gap between native registration and
	// publication of the inventory. Otherwise an early notification
	// could keep this root marked ready forever.
	if watcher, ok := d.watcher.(ownerWatcher); ok && ev.Op == FileModify {
		changes = watcher.TakeDirectoryChanges(ev.Path)
		if root && changes == nil {
			return // stale event after detachment
		}
	}
	for _, id := range games {
		edit, changed := changes[id]
		if changes != nil && !changed {
			continue
		}
		d.routeEvent(ctx, id, root, ev, changed && !edit)
	}
}
func (d *Daemon) routeEvent(ctx context.Context, id string, root bool, ev FileEvent, quiet bool) {
	d.mu.RLock()
	cfg, ok := d.cfg.Games[id]
	state, known := d.monitoring[id]
	generation := d.pluginGenerations[id]
	d.mu.RUnlock()
	if !ok || !cfg.Enabled {
		return
	}
	if ev.Op == FileRemove {
		if root {
			d.scanGame(ctx, id, cfg, true)
		}
		return
	}
	info := state.info
	if root && !known {
		info, _ = d.pluginUnitInfo(ctx, id)
	}
	if root && isExcludedSave(filepath.Base(ev.Path), cfg.ExcludeSaves) {
		return
	}
	if root != (info.Unit == unitDirectory) {
		return
	}
	if !root && !d.admits(cfg, filepath.Base(ev.Path)) {
		return
	}
	if ev.Data != nil && !root {
		d.parseAndPush(ctx, id, ev.Path, filepath.Base(ev.Path), ev.Data, false, generation)
		return
	}
	d.queueFile(
		ctx,
		fileJob{
			game:       id,
			path:       ev.Path,
			generation: generation,
			directory:  root,
			quiet:      quiet,
			members:    info.Members,
			exclude:    append(slices.Clone(cfg.ExcludeDirs), info.ExcludeDirs...),
		},
		nil,
	)
}

// Without a file worker, run the inventory synchronously after reporting.
func (d *Daemon) processInline(ctx context.Context, jobs []fileJob) {
	rankInventory(jobs)
	next := d.now().Add(heartbeatInterval)
	for _, job := range jobs {
		if ctx.Err() != nil {
			return
		}
		if now := d.now(); !now.Before(next) {
			d.sendHeartbeat(ctx)
			next = now.Add(heartbeatInterval)
		}
		d.processFile(ctx, job)
	}
}
