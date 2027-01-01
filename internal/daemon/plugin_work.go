package daemon

import (
	"context"
	"fmt"
	"sync"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

const maxPluginNotices = 64

// The event loop enqueues hints without waiting on the registry. Keep the
// latest hint per game and one periodic check, with one worker to drain them.
type pluginQueue struct {
	mu      sync.Mutex
	jobs    map[pluginJob]func()
	notices int
	wake    chan struct{}
	done    chan struct{}
}

type pluginJob struct{ kind, game string }

func startPluginWorker(ctx context.Context) *pluginQueue {
	queue := &pluginQueue{jobs: make(map[pluginJob]func()), wake: make(chan struct{}, 1), done: make(chan struct{})}
	go func() {
		defer close(queue.done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-queue.wake:
			}
			queue.mu.Lock()
			jobs := queue.jobs
			queue.jobs = make(map[pluginJob]func())
			queue.notices = 0
			queue.mu.Unlock()
			for _, job := range jobs {
				if ctx.Err() != nil {
					return
				}
				job()
			}
		}
	}()
	return queue
}

func (q *pluginQueue) enqueue(key pluginJob, job func()) bool {
	if q == nil {
		job()
		return true
	}
	q.mu.Lock()
	if key.kind == "notice" && q.jobs[key] == nil {
		if q.notices >= maxPluginNotices {
			q.mu.Unlock()
			return false
		}
		q.notices++
	}
	q.jobs[key] = job
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return true
}

// Keep only the fields used by activation. At capacity, fold new keys
// into one registry check for installed and pending plugins.
func (d *Daemon) enqueueNotice(ctx context.Context, notice *pb.PluginAvailable) {
	hint := &pb.PluginAvailable{GameId: notice.GameId, Version: notice.Version}
	key := pluginJob{"notice", hint.GameId}
	if !d.pluginQueue.enqueue(key, func() { d.handlePluginAvailable(ctx, hint) }) && d.plugins != nil {
		d.pluginQueue.enqueue(pluginJob{kind: "poll"}, func() { d.checkPluginUpdates(ctx) })
	}
}

// An announcement may race a discovery on the previous socket. The worker
// serializes completion and the decision to retry on the new socket.
func (d *Daemon) requestDiscovery(ctx context.Context, automatic bool) {
	d.discoveryQueue.enqueue(pluginJob{kind: "discover"}, func() {
		if automatic && d.discoverySent {
			return
		}
		if d.discoverGames(ctx) {
			d.discoverySent = true
		}
	})
}

// Only the event loop changes the pending set and builds the combined reply.
// The worker returns the original request pointer so even a disable followed
// by a re-enable at the same path cannot adopt a retired completion.
type pluginEnrollment struct {
	waiting map[string]*scanRequest
	results map[string]configGameResult // nil unless a config reply is outstanding
}

type pluginReady struct {
	id    string
	req   *scanRequest
	ready bool
}

func (d *Daemon) prepareEnrollment(
	ctx context.Context,
	session uint64,
	previous map[string]GameConfig,
	cmd *pathCommand,
	quiet bool,
) {
	var results map[string]configGameResult
	if cmd != nil {
		results = cmd.results
	}
	waiting := make(map[string]*scanRequest)
	var start []string
	for id, cfg := range d.cfg.Games {
		pending := d.readiness.waiting[id]
		refused := results[id].refused
		recheck := d.restoreEligible(cmd, id, cfg)
		switch {
		case !cfg.Enabled:
			if results != nil && !refused {
				results[id] = configGameResult{Success: true}
			}
		case pending != nil && pending.session == session && sameConfig(pending.cfg, cfg):
			waiting[id] = pending
		case sameConfig(previous[id], cfg) && (refused || !d.needsPluginRetry(id)):
			if recheck {
				d.requestScan(ctx, id, scanRequest{cfg: cfg, session: session, quiet: true})
			}
		default:
			waiting[id] = &scanRequest{cfg: cfg, session: session, quiet: quiet}
			start = append(start, id)
		}
	}
	d.readiness = pluginEnrollment{waiting: waiting, results: results}
	d.replyIfReady(ctx)
	for _, id := range start {
		d.enqueueReadiness(ctx, id, waiting[id])
	}
}

func (d *Daemon) needsPluginRetry(id string) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.unready[id]
}

func (d *Daemon) enqueueReadiness(ctx context.Context, id string, req *scanRequest) {
	d.pluginQueue.enqueue(pluginJob{"ready", id}, func() { d.checkReadiness(ctx, id, req) })
}

func (d *Daemon) checkReadiness(ctx context.Context, id string, req *scanRequest) {
	d.mu.RLock()
	current := sameConfig(d.cfg.Games[id], req.cfg)
	d.mu.RUnlock()
	if !current || ctx.Err() != nil || req.session != d.socketSession() {
		return
	}
	result := pluginReady{id, req, d.ensurePluginReady(ctx, id)}
	if d.pluginQueue == nil {
		d.finishReadiness(ctx, result)
		return
	}
	select {
	case d.prepared <- func(loop context.Context) { d.finishReadiness(loop, result) }:
	case <-ctx.Done():
	}
}

func (d *Daemon) finishReadiness(ctx context.Context, result pluginReady) {
	id, req := result.id, result.req
	if d.readiness.waiting[id] != req || ctx.Err() != nil || req.session != d.socketSession() ||
		!sameConfig(d.cfg.Games[id], req.cfg) {
		return
	}
	delete(d.readiness.waiting, id)
	d.mu.Lock()
	d.unready[id] = !result.ready
	d.mu.Unlock()
	ctx = context.WithValue(ctx, commandSession{}, req.session)
	if result.ready {
		d.requestScan(ctx, id, *req)
	}
	d.replyIfReady(ctx)
}

// A SAVE_REMOVED receipt received during path resolution must stay parked
// until a subsequent ConfigUpdate. Apply this exclusion only to the restore
// check for older commands, never to the stored filters or the inventory.
func (d *Daemon) deferRestore(result *pb.PushSaveResult) {
	d.mu.RLock()
	pending := d.matchResult(result)
	if pending == nil {
		d.mu.RUnlock()
		return
	}
	name := pending.candidate.saveName
	d.mu.RUnlock()
	game := canonicalGame(result.GameId)
	for _, cmd := range d.paths {
		if cmd.update == nil {
			continue
		}
		if cmd.parked == nil {
			cmd.parked = make(map[string][]string)
		}
		cmd.parked[game] = append(cmd.parked[game], name)
	}
}

func (d *Daemon) restoreEligible(cmd *pathCommand, id string, cfg GameConfig) bool {
	if cmd == nil || !cfg.Enabled || cmd.results[id].refused {
		return false
	}
	if names := cmd.parked[canonicalGame(id)]; len(names) > 0 {
		cfg.ExcludeSaves = append(names, cfg.ExcludeSaves...)
	}
	return d.reconsiderRemoved(id, cfg)
}

// GAME_REMOVED bypasses prepareEnrollment. A queued check can now exit
// without a completion, and a later enrollment must get a fresh request.
func (d *Daemon) retireReadiness(ctx context.Context, id string) {
	for _, cmd := range d.paths {
		if cmd.update.GetGames()[id] != nil {
			if cmd.removed == nil {
				cmd.removed = make(map[string]bool)
			}
			cmd.removed[id] = true
		}
	}
	delete(d.readiness.waiting, id)
	d.mu.Lock()
	delete(d.unready, id)
	d.mu.Unlock()
	if results := d.readiness.results; results != nil && results[id].Error == "" {
		results[id] = configGameResult{Error: "game removed"}
	}
	d.replyIfReady(ctx)
}

func (d *Daemon) replyIfReady(ctx context.Context) {
	if len(d.readiness.waiting) == 0 && d.readiness.results != nil {
		d.sendConfigResult(ctx, d.readiness.results)
		d.readiness.results = nil
	}
}

// HTTP cancellation stops the check, but a committed activation must still
// be reported and rescanned. Daemon shutdown cancels both phases.
type pluginUpdateContexts func(context.Context) (check, activation context.Context, cancel context.CancelFunc)

func newPluginUpdateContexts() (pluginUpdateContexts, context.CancelFunc) {
	lifetime, shutdown := context.WithCancel(context.Background())
	return func(request context.Context) (context.Context, context.Context, context.CancelFunc) {
		check, cancel := context.WithCancel(request)
		stop := context.AfterFunc(lifetime, cancel)
		return check, lifetime, func() {
			stop()
			cancel()
		}
	}, shutdown
}

// The daemon serializes publishing and reporting, but shutdown and canceled
// HTTP requests must never wait on a different caller's registry I/O.
func (d *Daemon) acquirePlugins(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case d.pluginGate <- struct{}{}:
		return true
	}
}

func (d *Daemon) releasePlugins() { <-d.pluginGate }

// pluginGate serializes publications. Drain admitted writes and fence new
// frames for just this game while the runner holds its module lookup lock.
// A failed promotion leaves the generation and normal save retries intact.
func (d *Daemon) publishPlugin(id string, info *pluginmgr.PluginInfo, commit func() error) error {
	d.lockDelivery()
	d.publishing = id
	d.mu.Unlock()

	err := commit()

	d.mu.Lock()
	defer d.mu.Unlock()
	d.publishing = ""
	if err != nil {
		return err
	}
	d.invalidateParser(id)
	// Events may arrive while other games in the batch are downloading.
	// They must use the new member selection alongside the new parser.
	if state, ok := d.monitoring[id]; ok && info != nil {
		state.info = *info
		d.monitoring[id] = state
	}
	return nil
}

func (d *Daemon) pluginTransaction(ctx context.Context) (context.Context, map[string]pluginmgr.Activation) {
	published := make(map[string]pluginmgr.Activation)
	publish := func(activation pluginmgr.Activation, info *pluginmgr.PluginInfo, commit func() error) error {
		if err := d.publishPlugin(activation.GameID, info, commit); err != nil {
			return err
		}
		published[activation.GameID] = activation
		return nil
	}
	return pluginmgr.WithBeforePublish(ctx, publish), published
}

// Defer scans until the manager has released its transaction lock. Only
// resume failed enrollments, preserving outstanding saves and confirmations.
func (d *Daemon) checkEnrolledPlugins(check, scan context.Context) ([]pluginmgr.Activation, error) {
	var ready []string
	check = pluginmgr.WithEnrollment(check, pluginmgr.Enrollment{
		Enabled: func(id string) bool {
			d.mu.RLock()
			defer d.mu.RUnlock()
			return d.cfg.Games[id].Enabled
		},
		Ready: func(id string) {
			if d.needsPluginRetry(id) {
				ready = append(ready, id)
			}
		},
	})
	updates, err := d.plugins.CheckForUpdates(check)
	for _, id := range ready {
		d.mu.Lock()
		cfg := d.cfg.Games[id]
		resume := cfg.Enabled && d.unready[id]
		delete(d.unready, id)
		d.mu.Unlock()
		if resume {
			d.scanGame(scan, id, cfg, true)
		}
	}
	if err != nil {
		return updates, fmt.Errorf("check for updates: %w", err)
	}
	return updates, nil
}

func (d *Daemon) announcePlugin(ctx context.Context, update pluginmgr.Activation) {
	d.sendMessage(ctx, &pb.Message{Payload: &pb.Message_PluginUpdated{PluginUpdated: &pb.PluginUpdated{
		GameId: update.GameID, Version: update.Version,
	}}})
}

func (d *Daemon) pluginActivated(
	ctx context.Context,
	update pluginmgr.Activation,
	published map[string]pluginmgr.Activation,
) {
	d.lockDelivery()
	cfg, ok := d.cfg.Games[update.GameID]
	delete(d.unready, update.GameID)
	if _, already := published[update.GameID]; !already && ok {
		d.invalidateParser(update.GameID)
	}
	d.mu.Unlock()
	d.announcePlugin(ctx, update)
	if ok && cfg.Enabled {
		d.scanGame(ctx, update.GameID, cfg, true)
	}
}
