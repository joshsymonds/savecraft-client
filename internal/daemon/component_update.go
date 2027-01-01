package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

// ErrUpToDate distinguishes a completed check from a failed one.
var ErrUpToDate = errors.New("already up to date")
var errUpdateBusy = errors.New("component update already in progress")

const componentUpdateFailed = localapi.ComponentUpdateFailed

const trayComponent = "tray"

// autoApplyGracePeriod gives the tray time to show the upgrade badge.
const autoApplyGracePeriod = 15 * time.Minute

// SetRestartFunc installs the callback that prepares a replacement process.
func (d *Daemon) SetRestartFunc(fn func(daemonPath, trayPath string) error) {
	d.restartFunc = fn
}

// SetUpdateShutdown requests graceful shutdown after the replacement has
// acknowledged the handoff. The launcher still has to confirm readiness.
func (d *Daemon) SetUpdateShutdown(stop func()) {
	d.exitFunc = func(int) { stop() }
	d.gracefulUpdate = true
}

func (r *CheckResult) version() string {
	if r != nil {
		if r.Daemon != nil {
			return r.Daemon.Version
		}
		if r.Tray != nil {
			return r.Tray.Version
		}
	}
	return ""
}

// PendingVersion reports either component still awaiting application.
func (d *Daemon) PendingVersion() string {
	version, _ := d.UpdateStatus()
	return version
}

// UpdateStatus snapshots the release and safe failure together for /boot.
func (d *Daemon) UpdateStatus() (version, failure string) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if v := d.pendingUpdate.version(); v != "" {
		return v, d.updateFailure
	}
	return d.recovered.version(), d.updateFailure
}

// A tray check can fail before there is an installable offer or version.
func (d *Daemon) hasUpdateWork() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.pendingUpdate.version() != "" || d.recovered.version() != "" ||
		(d.pendingUpdate != nil && d.pendingUpdate.trayFailure != nil)
}

// StorePendingUpdate retains checked components for a later attempt.
func (d *Daemon) StorePendingUpdate(result *CheckResult) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pendingUpdate = result
	d.checked(result, result.checkFailure())
}

func (d *Daemon) componentFailure(ctx context.Context, version, message string, err error) {
	d.mu.Lock()
	d.updateFailure = message
	d.mu.Unlock()
	d.log.ErrorContext(ctx, componentUpdateFailed, slog.Any("error", err))
	d.sendMessage(
		ctx,
		&pb.Message{
			Payload: &pb.Message_SourceUpdateFailed{
				SourceUpdateFailed: &pb.SourceUpdateFailed{Version: version, Message: message},
			},
		},
	)
}

// TrayCheckError can accompany an independently verified daemon offer.
// Only the release identity crosses a restart. Retry always checks afresh.
type TrayCheckError struct {
	Version string
	Cause   error
}

func (e *TrayCheckError) Error() string { return "tray check: " + e.Cause.Error() }
func (e *TrayCheckError) Unwrap() error { return e.Cause }

func (d *Daemon) waitForUpdates() {
	d.mu.RLock()
	done := d.update.done
	d.mu.RUnlock()
	if done != nil {
		<-done
	}
}

func (d *Daemon) checkSelfUpdate(ctx context.Context) {
	if d.updater != nil && d.beginUpdate() {
		d.runCheck(ctx, updateCheck{})
	}
}

// Failed checks are recorded here. Callers publish successful observations
// only after deciding whether to accept the selection.
func (d *Daemon) checkedRelease(ctx context.Context, target string) (*CheckResult, error) {
	d.checking(target)
	platform := runtime.GOOS + "-" + runtime.GOARCH
	var result *CheckResult
	var err error
	if target == "" {
		result, err = d.updater.Check(ctx, d.cfg.Version, platform)
	} else {
		result, err = d.updater.CheckVersion(ctx, d.cfg.Version, platform, target)
	}
	if ctx.Err() != nil {
		d.health.discardCheck(nil)
		return nil, fmt.Errorf("check release: %w", ctx.Err())
	}
	if failure, ok := errors.AsType[*TrayCheckError](err); ok {
		if d.cfg.TrayBinaryPath == "" {
			return result, nil
		}
		d.mu.Lock()
		if d.olderOffer(failure.Version) {
			d.mu.Unlock()
			d.health.discardCheck(err)
			return nil, ErrUpToDate
		}
		d.stopApplyTimer()
		d.pendingUpdate = &CheckResult{trayFailure: failure, retryTarget: target}
		d.recovered.TrayVersion = failure.Version
		d.mu.Unlock()
		d.componentFailure(ctx, failure.Version, "tray check failed. "+d.componentAdvice(ctx, trayComponent, err), err)
		if result == nil || result.Daemon == nil {
			d.checked(nil, failure)
			return nil, failure
		}
		return &CheckResult{Daemon: result.Daemon, trayFailure: failure, retryTarget: target}, nil
	}
	if err != nil && !errors.Is(err, ErrUpToDate) {
		d.checked(nil, err)
		if target == "" {
			target = d.cfg.Version
		}
		d.componentFailure(ctx, target, "release check failed", err)
		return nil, &operationError{"check release", err}
	}
	if result != nil && d.cfg.TrayBinaryPath == "" {
		result = &CheckResult{Daemon: result.Daemon}
	}
	return result, nil
}

func (d *Daemon) reconcileComponents(ctx context.Context, target string) {
	result, checkErr := d.checkedRelease(ctx, target)
	if checkErr != nil {
		return
	}
	d.mu.Lock()
	push := target != ""
	// A stable miss or an older release cannot retire a checked candidate.
	if d.olderOffer(result.version()) && (target == "" || d.olderOffer(target)) {
		d.mu.Unlock()
		d.health.discardCheck(result.checkFailure())
		return
	}
	// A newer notice arrived during verification. If unsupported,
	// reverify this fallback before applying it.
	if d.update.preferNewer(target) {
		d.mu.Unlock()
		d.health.discardCheck(result.checkFailure())
		return
	}
	d.checked(result, result.checkFailure())
	d.stopApplyTimer()
	d.pendingUpdate = result
	if result.version() == "" {
		if push && target == d.cfg.Version {
			d.trayChecked = true
		}
		d.clearUpdate()
		d.mu.Unlock()
		return
	}
	// Avoid repeating a failed install or handoff on every reconnect.
	// Preserve the original deadline. Manual retry is immediate.
	delay := autoApplyGracePeriod
	if result.Daemon != nil && result.Daemon.Version == d.retryVersion {
		delay = time.Until(d.retryAfter)
		push = delay <= 0
	}
	if !push {
		d.scheduleApply(ctx, delay)
	}
	d.mu.Unlock()
	if push {
		d.applyPush(ctx, result)
	}
}

func (d *Daemon) applyPush(ctx context.Context, result *CheckResult) {
	err := d.installComponents(ctx, result)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err == nil {
		if result.Tray != nil {
			d.trayChecked = true
		}
		return
	}
	d.log.DebugContext(ctx, "pushed update remains pending")
	if !d.update.restarting && d.pendingUpdate != nil && d.pendingUpdate.Daemon != nil {
		d.scheduleApply(ctx, time.Until(d.retryAfter))
	}
}

func (d *Daemon) stopApplyTimer() {
	if d.autoApplyTimer != nil {
		d.autoApplyTimer.Stop()
		d.autoApplyTimer = nil
		d.update.due = nil
	}
}

func (d *Daemon) clearUpdate() {
	d.pendingUpdate = nil
	d.recovered = UpdateRecovery{}
	d.retryVersion = ""
	d.updateFailure = ""
}

// RequestRestart acknowledges accepted work without holding the HTTP request
// open through downloads. A tray-only repair still owes the caller a restart.
func (d *Daemon) RequestRestart(ctx context.Context, plain func() error) error {
	if !d.beginUpdate() {
		return errUpdateBusy
	}
	if ctx.Err() != nil {
		d.finishUpdate(ctx)
		return fmt.Errorf("restart: %w", ctx.Err())
	}
	if !d.hasUpdateWork() {
		defer d.finishUpdate(ctx)
		return d.restartUnchanged(plain, nil)
	}
	if d.updater == nil {
		d.finishUpdate(ctx)
		return errors.New("component updater unavailable")
	}
	go func() {
		defer d.finishUpdate(ctx)
		restarted, err := d.applyPending(ctx)
		trayFailure, trayOnly := errors.AsType[*TrayCheckError](err)
		if !restarted && (err == nil || trayOnly) && ctx.Err() == nil {
			if err = d.restartUnchanged(plain, trayFailure); err != nil {
				d.componentFailure(ctx, d.cfg.Version, "restart failed", err)
			}
		}
	}()
	return nil
}

// A failed tray check leaves the daemon usable. Pass the retry to its successor.
func (d *Daemon) restartUnchanged(plain func() error, failure *TrayCheckError) error {
	var recovery UpdateRecovery
	if failure != nil {
		recovery.TrayVersion = failure.Version
	}
	d.mu.Lock()
	d.handoff = recovery
	d.mu.Unlock()
	return plain()
}

// ApplyPendingUpdate applies the pending selection synchronously.
func (d *Daemon) ApplyPendingUpdate(ctx context.Context) (bool, error) {
	if !d.beginUpdate() {
		return true, errUpdateBusy
	}
	defer d.finishUpdate(ctx)
	handled := d.hasUpdateWork()
	_, err := d.applyPending(ctx)
	return handled, err
}

func (d *Daemon) applyPending(ctx context.Context) (bool, error) {
	if ctx.Err() != nil {
		return false, fmt.Errorf("component update: %w", ctx.Err())
	}
	d.mu.Lock()
	result := d.pendingUpdate
	target := d.recovered.DaemonVersion
	if result != nil {
		target = result.retryTarget
	} else if target == "" && d.recovered.TrayVersion == d.cfg.Version {
		target = d.cfg.Version
	}
	d.stopApplyTimer()
	// A verified daemon offer doesn't settle a failed tray check. Recheck
	// both components on retry, even if the daemon still has a version.
	retry := (result != nil && result.trayFailure != nil) ||
		(result.version() == "" && d.recovered.version() != "")
	d.mu.Unlock()
	if retry {
		// Handoff carries version/status only. Re-establish trust on the new updater.
		var err error
		result, err = d.checkedRelease(ctx, target)
		if err != nil {
			return false, err
		}
		d.checked(result, result.checkFailure())
		if result.version() == "" {
			d.mu.Lock()
			d.clearUpdate()
			d.mu.Unlock()
		}
	}
	if result.version() == "" {
		return false, nil
	}
	return result.Daemon != nil, d.installComponents(ctx, result)
}

// Use the same allowlist for local diagnostics and the hosted failure event.
func (d *Daemon) componentAdvice(ctx context.Context, component string, err error) string {
	step, _ := errors.AsType[UpdateError](err)
	category, advice := localapi.UpdateDiagnostic(string(step))
	switch component {
	case "daemon":
		d.log.ErrorContext(ctx, "daemon update failed", slog.String("error_type", category))
	case trayComponent:
		d.log.ErrorContext(ctx, "tray update failed", slog.String("error_type", category))
	}
	return advice
}

func (d *Daemon) installComponents(ctx context.Context, result *CheckResult) error {
	if d.updater == nil {
		return errors.New("component updater unavailable")
	}
	release := result.version()
	d.mu.Lock()
	d.update.applying = release
	d.mu.Unlock()
	d.sendMessage(
		ctx,
		&pb.Message{
			Payload: &pb.Message_SourceUpdateStarted{SourceUpdateStarted: &pb.SourceUpdateStarted{Version: release}},
		},
	)
	var failed CheckResult
	var failures []error
	var messages []string
	// Only fixed categories and recovery instructions can cross the process boundary.
	record := func(component string, err error) {
		advice := d.componentAdvice(ctx, component, err)
		messages = append(messages, component+" failed. "+advice)
		failures = append(failures, fmt.Errorf("%s: %w", component, err))
	}
	if result.Daemon != nil {
		if err := d.applyObserved(ctx, result.Daemon, d.cfg.BinaryPath, false); err != nil {
			failed.Daemon = result.Daemon
			record("daemon", err)
		}
	}
	if result.Tray != nil && d.cfg.TrayBinaryPath != "" {
		if err := d.applyObserved(ctx, result.Tray, d.cfg.TrayBinaryPath, true); err != nil {
			failed.Tray = result.Tray
			record(trayComponent, err)
		}
	}
	restarting := result.Daemon != nil && failed.Daemon == nil
	if restarting {
		d.prepareHandoff(result, failed.Tray)
		d.health.observe(&d.health.daemon, release, pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_RESTARTING, 0)
		if err := d.restartFunc(d.cfg.BinaryPath, d.cfg.TrayBinaryPath); err != nil {
			failed.Daemon = result.Daemon
			restarting = false
			d.health.observe(
				&d.health.daemon,
				release,
				pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_FAILED,
				pb.HealthCategory_HEALTH_CATEGORY_UPDATE_RESTART,
			)
			record("restart", err)
		}
	}
	if result.trayFailure != nil {
		failed.trayFailure = result.trayFailure
		failed.retryTarget = result.retryTarget
		failures = append(failures, result.trayFailure)
		messages = append(messages, "tray check failed")
	}
	err := errors.Join(failures...)
	if err != nil {
		d.storeFailedUpdate(&failed)
		if result.trayFailure == nil || len(failures) > 1 {
			d.componentFailure(ctx, release, strings.Join(messages, ", "), err)
		}
	} else {
		d.mu.Lock()
		d.clearUpdate()
		d.mu.Unlock()
	}
	if restarting {
		d.shutdownForUpdate(ctx)
	}
	return err
}

func (d *Daemon) storeFailedUpdate(failed *CheckResult) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pendingUpdate = failed
	if failed.Daemon != nil {
		d.retryVersion = failed.Daemon.Version
		d.retryAfter = time.Now().Add(autoApplyGracePeriod)
	}
}

func (d *Daemon) shutdownForUpdate(ctx context.Context) {
	d.mu.Lock()
	d.update.restarting = true
	d.mu.Unlock()
	if !d.gracefulUpdate {
		d.sendShutdown(ctx)
	}
	d.exitFunc(0)
}

func (d *Daemon) prepareHandoff(result *CheckResult, failedTray *UpdateInfo) {
	recovery := UpdateRecovery{DaemonVersion: result.Daemon.Version}
	if result.trayFailure != nil {
		recovery.TrayVersion = result.trayFailure.Version
	} else if failedTray != nil {
		recovery.TrayVersion = failedTray.Version
	}
	d.mu.Lock()
	d.handoff = recovery
	d.mu.Unlock()
}

// SetReadyFunc registers the startup readiness check run before the event loop.
func (d *Daemon) SetReadyFunc(fn func() error) { d.readyFunc = fn }

// UpdateRecovery carries only failed release identities, never download
// addresses or verification decisions, across a process boundary.
type UpdateRecovery struct {
	DaemonVersion string
	TrayVersion   string
}

func (r UpdateRecovery) version() string {
	if r.DaemonVersion != "" {
		return r.DaemonVersion
	}
	return r.TrayVersion
}

const startupFailure = "replacement startup failed"

// RestoreUpdates reinstates retry status after a failed handoff or partial update.
func (d *Daemon) RestoreUpdates(ctx context.Context, recovery UpdateRecovery, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	// A handoff carries retry status only. Never echo malformed values
	// or let them displace a supported release.
	if !ValidUpdateVersion(d.cfg.Version, recovery.DaemonVersion) {
		recovery.DaemonVersion = ""
	}
	if !ValidUpdateVersion(d.cfg.Version, recovery.TrayVersion) {
		recovery.TrayVersion = ""
	}
	d.recovered = recovery
	if recovery.TrayVersion != "" {
		d.updateFailure = "tray failed"
	}
	if err != nil {
		d.health.observe(
			&d.health.daemon,
			recovery.DaemonVersion,
			pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_FAILED,
			pb.HealthCategory_HEALTH_CATEGORY_UPDATE_RESTART,
		)
		d.retryVersion = recovery.DaemonVersion
		d.retryAfter = time.Now().Add(autoApplyGracePeriod)
		d.updateFailure = startupFailure
		if recovery.TrayVersion != "" {
			d.updateFailure += ", tray failed"
		}
		d.log.ErrorContext(ctx, startupFailure, slog.Any("error", err))
	}
}

// The recovery loop starts before the WebSocket. Report on first connection.
func (d *Daemon) reportRecoveredStart(ctx context.Context) {
	d.mu.RLock()
	release, message := d.recovered.version(), d.updateFailure
	d.mu.RUnlock()
	if release != "" {
		d.sendMessage(ctx, &pb.Message{Payload: &pb.Message_SourceUpdateFailed{
			SourceUpdateFailed: &pb.SourceUpdateFailed{Version: release, Message: message},
		}})
	}
}

// Handoff returns the release being launched and any outstanding tray failure.
func (d *Daemon) Handoff() UpdateRecovery {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.handoff
}
