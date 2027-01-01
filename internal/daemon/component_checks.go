package daemon

import (
	"context"
	"regexp"
	"slices"
	"time"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/version"
)

const (
	maxUpdateVersionBytes = 32
	maxUpdateTargets      = 8
)

var stagingVersionPattern = regexp.MustCompile(`^0\.0\.0-dev\.([1-9][0-9]{0,8})\.[0-9a-f]{7}$`)
var updateVersionPattern = regexp.MustCompile(`^[0-9]{1,18}(\.[0-9]{1,18})*$`)

// ValidUpdateVersion bounds the immutable path segment. Only a staging
// build can accept staging notices. The running version is compiled in.
func ValidUpdateVersion(current, target string) bool {
	if len(target) > maxUpdateVersionBytes {
		return false
	}
	if stagingVersionPattern.MatchString(current) {
		return stagingVersionPattern.MatchString(target)
	}
	return updateVersionPattern.MatchString(target)
}

// NewerUpdate compares desktop releases. Only the run number orders
// staging builds, even if a commit prefix happens to be all digits.
func NewerUpdate(latest, current string) bool {
	newRun := stagingVersionPattern.FindStringSubmatch(latest)
	oldRun := stagingVersionPattern.FindStringSubmatch(current)
	if newRun != nil && oldRun != nil {
		return version.IsNewer(newRun[1], oldRun[1])
	}
	return version.IsNewer(latest, current)
}

type updateAttempt struct {
	target string
	at     time.Time
}

// Keep replies to a queued command bound to its issuing socket, even
// when the preceding check started before a reconnect.
type updateCheck struct {
	target  string
	session uint64
}

// One check, install or manual restart, joined on shutdown. Protected by mu.
// Stable polling and local tray recovery each have their own slot, independent
// of the bounded queue of notice versions. Never retain the notice itself.
type updateFlight struct {
	done       chan struct{}
	active     updateCheck
	applying   string
	queued     []updateCheck
	poll       bool
	repair     bool
	restarting bool
	due        *CheckResult
}

func (d *Daemon) beginUpdate() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.update.done != nil {
		return false
	}
	d.update.done = make(chan struct{})
	return true
}

// Older agents can replace only the daemon and leave no retry marker.
// Try the running release without depending on a socket, and retry on
// connection (including a connect racing a failed startup check).
func (d *Daemon) checkOwnTray(ctx context.Context, periodic bool) {
	if d.updater == nil || d.cfg.TrayBinaryPath == "" || !ValidUpdateVersion(d.cfg.Version, d.cfg.Version) {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if periodic {
		d.trayChecked = false
	}
	if !d.trayChecked {
		d.update.repair = true
		d.dispatchCheck(ctx)
	}
}

func (d *Daemon) startCheck(ctx context.Context, notice *pb.SourceUpdateAvailable) {
	if d.updater == nil || ctx.Err() != nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if notice == nil {
		d.update.poll = true
	} else if !d.queueNotice(ctx, notice.Version) {
		return
	}
	d.dispatchCheck(ctx)
}

// Coalesce replays even when an unsupported release fails before Apply.
// Limit distinct pushes per minute without letting a bogus high version
// become a rollback floor or displace an already queued supported release.
func (d *Daemon) queueNotice(ctx context.Context, target string) bool {
	if !ValidUpdateVersion(d.cfg.Version, target) || d.olderTarget(target) ||
		target == d.update.active.target || target == d.update.applying ||
		(target == d.cfg.Version && d.cfg.TrayBinaryPath == "") {
		return false
	}
	now := time.Now()
	d.recentUpdates = slices.DeleteFunc(d.recentUpdates, func(a updateAttempt) bool {
		return now.Sub(a.at) >= time.Minute
	})
	for _, attempt := range d.recentUpdates {
		if attempt.target == target {
			return false
		}
	}
	check := updateCheck{target: target}
	if session, ok := ctx.Value(commandSession{}).(uint64); ok {
		check.session = session
	}
	if len(d.recentUpdates) >= maxUpdateTargets || !d.update.enqueue(check) {
		return false
	}
	d.recentUpdates = append(d.recentUpdates, updateAttempt{target, now})
	return true
}

// Prefer the newest release, keeping fallbacks for unsupported platforms.
func (f *updateFlight) enqueue(check updateCheck) bool {
	if len(f.queued) >= maxUpdateTargets {
		return false
	}
	i := 0
	for i < len(f.queued) && NewerUpdate(f.queued[i].target, check.target) {
		i++
	}
	if i < len(f.queued) && f.queued[i].target == check.target {
		return false
	}
	f.queued = slices.Insert(f.queued, i, check)
	return true
}

func (f *updateFlight) preferNewer(target string) bool {
	return target != "" && len(f.queued) > 0 && NewerUpdate(f.queued[0].target, target) && f.enqueue(f.active)
}

func (d *Daemon) olderTarget(target string) bool {
	return (target != d.cfg.Version && !NewerUpdate(target, d.cfg.Version)) || d.olderOffer(target)
}

func (d *Daemon) olderOffer(release string) bool {
	return NewerUpdate(d.pendingUpdate.version(), release) ||
		NewerUpdate(d.recovered.version(), release)
}

// Requires mu. A queued stable poll gets a turn even during a burst of pushes.
func (d *Daemon) nextCheck() (updateCheck, bool) {
	flight := &d.update
	if flight.poll {
		flight.poll = false
		return updateCheck{}, true
	}
	for len(flight.queued) != 0 {
		check := flight.queued[0]
		flight.queued = flight.queued[1:]
		if check.target != flight.applying && !d.olderTarget(check.target) {
			return check, true
		}
	}
	if flight.repair && !d.trayChecked && !d.olderOffer(d.cfg.Version) {
		flight.repair = false
		return updateCheck{target: d.cfg.Version}, true
	}
	return updateCheck{}, false
}

func (d *Daemon) dispatchCheck(ctx context.Context) {
	if d.update.done == nil {
		d.update.done = make(chan struct{})
		d.advanceUpdate(ctx)
	}
}

// Keep the reservation through queued checks so shutdown joins all work.
// Checking the queue and releasing the reservation must be atomic.
func (d *Daemon) finishUpdate(ctx context.Context) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.advanceUpdate(ctx)
}

func (d *Daemon) advanceUpdate(ctx context.Context) {
	if ctx.Err() == nil && !d.update.restarting {
		if d.update.due != nil && d.update.due == d.pendingUpdate {
			d.update.due = nil
			go d.applyDue(ctx)
			return
		}
		if check, ok := d.nextCheck(); ok {
			d.update.active = check
			go d.runCheck(ctx, check)
			return
		}
	}
	close(d.update.done)
	d.update = updateFlight{}
}

func (d *Daemon) runCheck(ctx context.Context, check updateCheck) {
	defer d.finishUpdate(ctx)
	if ctx.Err() != nil {
		return
	}
	if check.session != 0 {
		ctx = context.WithValue(ctx, commandSession{}, check.session)
	}
	d.reconcileComponents(ctx, check.target)
}

// A timer firing during a check must neither lose the retry nor apply a
// different selection that replaced it while it waited.
func (d *Daemon) scheduleApply(ctx context.Context, delay time.Duration) {
	result := d.pendingUpdate
	d.autoApplyTimer = time.AfterFunc(delay, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if result == d.pendingUpdate && ctx.Err() == nil {
			d.update.due = result
			d.dispatchCheck(ctx)
		}
	})
}

func (d *Daemon) applyDue(ctx context.Context) {
	defer d.finishUpdate(ctx)
	if _, err := d.applyPending(ctx); err != nil {
		d.log.DebugContext(ctx, "automatic update deferred")
	}
}
