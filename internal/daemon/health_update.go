package daemon

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"time"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/version"
)

type updateObservation struct {
	target  string
	stage   pb.HealthUpdateStage
	failure pb.HealthCategory
}

func (u updateObservation) report(staging bool) *pb.HealthUpdate {
	if u.stage == 0 {
		return nil
	}
	r := &pb.HealthUpdate{Stage: u.stage.Enum(), TargetVersion: publicVersion(u.target, staging)}
	if u.stage == pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_FAILED && u.failure != 0 {
		r.FailureCategory = u.failure.Enum()
	}
	return r
}

type componentHealth struct {
	current    updateObservation
	checking   updateObservation // temporary until selection accepts a result
	retryCheck pb.HealthCategory
	retry      updateObservation // preserve the last failed attempt through rechecks
}

func (c *componentHealth) observation() updateObservation {
	if c.checking.stage != 0 {
		return c.checking
	}
	return c.current
}

func updateCategory(err error, fallback pb.HealthCategory) pb.HealthCategory {
	step, _ := errors.AsType[UpdateError](err)
	switch step {
	case ErrUpdateDownload:
		return pb.HealthCategory_HEALTH_CATEGORY_UPDATE_DOWNLOAD
	case ErrUpdateSignature, ErrUpdateChecksum, ErrUpdateVersion, ErrUpdateOrigin:
		return pb.HealthCategory_HEALTH_CATEGORY_UPDATE_VERIFY
	case ErrUpdateStorage:
		return pb.HealthCategory_HEALTH_CATEGORY_UPDATE_INSTALL
	default:
		return fallback
	}
}

func (health *ProcessHealth) observe(
	component *componentHealth,
	target string,
	stage pb.HealthUpdateStage,
	failure pb.HealthCategory,
) {
	health.mu.Lock()
	defer health.mu.Unlock()
	health.observeLocked(component, target, stage, failure)
}

func (health *ProcessHealth) observeLocked(
	component *componentHealth,
	target string,
	stage pb.HealthUpdateStage,
	failure pb.HealthCategory,
) {
	if !version.Public(target) && version.StagingRun(target) == 0 {
		target = ""
	}
	previous := component.observation().stage
	component.current = updateObservation{target, stage, failure}
	if previous == pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_ROLLED_BACK && failure != 0 {
		// A confirmed restore is the latest stage. The failed attempt still counts.
		component.current.stage = previous
	}
	switch {
	case failure != 0:
		increment(&health.totals.outcomes[failure].failures)
		if previous == pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_CHECKING {
			component.retryCheck = failure
		} else {
			component.retry = component.current
		}
	case stage == pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_INSTALLING:
		if component.retry.failure != 0 && target != "" && target == component.retry.target {
			increment(&health.totals.outcomes[component.retry.failure].retries)
		}
		component.retry = updateObservation{}
	case stage == pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_IDLE:
		component.retry = updateObservation{}
	}
}

func (d *Daemon) checking(target string) {
	health := d.health
	health.mu.Lock()
	defer health.mu.Unlock()
	check := updateObservation{target: target, stage: pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_CHECKING}
	// A check of the running release can only repair the tray. The
	// authenticated announcement may arrive while this check is in flight.
	if target == "" || target != d.cfg.Version || d.cfg.TrayBinaryPath == "" {
		health.daemon.checking = check
	}
	if d.cfg.TrayBinaryPath != "" {
		health.tray.checking = check
	}
	// Both paths fetch a manifest, including a retry after a shared failure.
	for _, component := range []*componentHealth{&health.daemon, &health.tray} {
		if component.retryCheck != 0 {
			increment(&health.totals.outcomes[component.retryCheck].retries)
			component.retryCheck = 0
		}
	}
}

func (r *CheckResult) checkFailure() error {
	if r != nil && r.trayFailure != nil {
		return r.trayFailure
	}
	return nil
}

// A discarded selection still counts any failed check it performed.
func (health *ProcessHealth) discardCheck(err error) {
	health.mu.Lock()
	defer health.mu.Unlock()
	health.clearCheckLocked()
	if err != nil {
		category := updateCategory(err, pb.HealthCategory_HEALTH_CATEGORY_UPDATE_CHECK)
		increment(&health.totals.outcomes[category].failures)
	}
}

func (health *ProcessHealth) clearCheckLocked() {
	health.daemon.checking = updateObservation{}
	health.tray.checking = updateObservation{}
}

func (d *Daemon) checked(result *CheckResult, err error) {
	health := d.health
	health.mu.Lock()
	defer health.mu.Unlock()
	defer health.clearCheckLocked()
	trayErr, trayOnly := errors.AsType[*TrayCheckError](err)
	repair := health.tray.checking.stage != 0 && health.daemon.checking.stage == 0
	if err != nil && !trayOnly && !errors.Is(err, ErrUpToDate) {
		component := &health.daemon
		if repair {
			component = &health.tray
		} else {
			// A shared manifest failure is one failure. No separate tray result.
			health.observeLocked(&health.tray, "", 0, 0)
		}
		health.observeLocked(
			component,
			component.checking.target,
			pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_FAILED,
			updateCategory(err, pb.HealthCategory_HEALTH_CATEGORY_UPDATE_CHECK),
		)
		return
	}
	if result == nil {
		result = &CheckResult{}
	}
	offer := func(component *componentHealth, info *UpdateInfo) {
		if info == nil {
			health.observeLocked(component, "", pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_IDLE, 0)
		} else {
			health.observeLocked(component, info.Version, pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_OFFERED, 0)
		}
	}
	// A successful repair check can settle a prior shared manifest
	// failure, but cannot supersede a daemon release observation.
	if !repair || health.daemon.current.target == "" {
		offer(&health.daemon, result.Daemon)
	}
	if d.cfg.TrayBinaryPath != "" {
		if trayOnly {
			health.observeLocked(
				&health.tray,
				trayErr.Version,
				pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_FAILED,
				updateCategory(err, pb.HealthCategory_HEALTH_CATEGORY_UPDATE_CHECK),
			)
		} else {
			offer(&health.tray, result.Tray)
		}
	}
}

type updateProgressKey struct{}

// ObserveUpdateStage records an observed Apply step without changing selection,
// verification or publication. Calls outside an instrumented Apply are inert.
func ObserveUpdateStage(ctx context.Context, stage pb.HealthUpdateStage) {
	if fn, ok := ctx.Value(updateProgressKey{}).(func(pb.HealthUpdateStage)); ok {
		fn(stage)
	}
}

func (d *Daemon) applyObserved(ctx context.Context, info *UpdateInfo, path string, tray bool) error {
	health := d.health
	component := &health.daemon
	if tray {
		component = &health.tray
	}
	observe := func(stage pb.HealthUpdateStage) {
		health.observe(component, info.Version, stage, 0)
	}
	observe(pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_INSTALLING)
	err := d.updater.Apply(context.WithValue(ctx, updateProgressKey{}, observe), info, path)
	switch {
	case err != nil:
		health.observe(
			component,
			info.Version,
			pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_FAILED,
			updateCategory(err, pb.HealthCategory_HEALTH_CATEGORY_UPDATE_INSTALL),
		)
	case tray:
		observe(pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_INSTALLED)
	default:
		observe(pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_STAGED)
	}
	if tray {
		select {
		case d.trayProbe <- struct{}{}:
		default:
		}
	}
	return err //nolint:wrapcheck // Preserve the updater error for the existing component classifier.
}

// ObserveInstallation is called only after publication of the staged daemon
// and startup confirmation. A plain restart does not establish installation.
func (d *Daemon) ObserveInstallation() {
	health := d.health
	health.observe(&health.daemon, d.cfg.Version, pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_INSTALLED, 0)
}

func (health *ProcessHealth) authenticated() {
	health.mu.Lock()
	defer health.mu.Unlock()
	if health.daemon.current.stage == pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_INSTALLED {
		health.daemon.current.stage = pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_RECONNECTED
	}
}

// ObserveRollback requires positive evidence that the previous image was restored.
func (d *Daemon) ObserveRollback(target string) {
	health := d.health
	health.observe(&health.daemon, target, pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_ROLLED_BACK, 0)
}

// A single reader samples installed Windows metadata away from both the
// heartbeat and the update worker. Never execute a tray to learn its version.
func (d *Daemon) startTrayProbe(ctx context.Context) {
	source, ok := d.updater.(interface{ InstalledTrayVersion() string })
	if !ok || runtime.GOOS != healthWindows || d.cfg.TrayBinaryPath == "" {
		return
	}
	go d.probeTray(ctx, source.InstalledTrayVersion)
}

func (d *Daemon) probeTray(ctx context.Context, read func() string) {
	ticker := time.NewTicker(healthInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		v := read()
		if publicVersion(v, version.StagingRun(d.cfg.Version) != 0) == nil {
			v = ""
		}
		d.health.mu.Lock()
		d.health.trayVersion = strings.Clone(v)
		d.health.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-d.trayProbe:
		}
	}
}
