package daemon

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

func TestHealthComponentProgress(t *testing.T) {
	const release = "2.5.5.123456789012345678"
	updater := &fakeUpdater{
		checkResult: &CheckResult{Daemon: &UpdateInfo{Version: release}},
		applyErr:    ErrUpdateSignature,
	}
	d := New(Config{Version: "2.5.4"}, nil, nil, nil, newFakeWSClient(), nil, updater, nil)
	d.checkSelfUpdate(t.Context())
	now := time.Now()
	report := d.healthReport(now)
	if report.DaemonUpdate.GetStage() != pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_OFFERED ||
		report.DaemonUpdate.GetTargetVersion() != release {
		t.Fatal(report)
	}
	if _, err := d.ApplyPendingUpdate(t.Context()); !errors.Is(err, ErrUpdateSignature) {
		t.Fatal(err)
	}
	failed := d.healthReport(now.Add(time.Minute))
	if failed.DaemonUpdate.GetStage() != pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_FAILED ||
		failed.DaemonUpdate.GetFailureCategory() != pb.HealthCategory_HEALTH_CATEGORY_UPDATE_VERIFY {
		t.Fatal(failed)
	}
	assertOutcome(t, failed, pb.HealthCategory_HEALTH_CATEGORY_UPDATE_VERIFY, 0, 1)
	updater.applyErr = nil
	d.SetRestartFunc(func(string, string) error { return errors.New("private launch error") })
	if _, err := d.ApplyPendingUpdate(t.Context()); err == nil {
		t.Fatal("restart failure expected")
	}
	retry := d.healthReport(now.Add(2 * time.Minute))
	assertOutcome(t, retry, pb.HealthCategory_HEALTH_CATEGORY_UPDATE_VERIFY, 1, 1)
	assertOutcome(t, retry, pb.HealthCategory_HEALTH_CATEGORY_UPDATE_RESTART, 0, 1)
	d.ObserveRollback(release)
	rollback := d.healthReport(now.Add(3 * time.Minute))
	if rollback.DaemonUpdate.GetStage() != pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_ROLLED_BACK ||
		rollback.DaemonUpdate.FailureCategory != nil {
		t.Fatal(rollback)
	}
	next := newSyncFixture("d2r").d
	next.cfg.Version = release
	next.ObserveInstallation()
	if next.healthReport(now).DaemonUpdate.GetStage() != pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_INSTALLED {
		t.Fatal("missing install")
	}
	next.announceOnline(t.Context())
	connected := next.healthReport(now.Add(time.Minute))
	if connected.DaemonUpdate.GetStage() != pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_RECONNECTED ||
		connected.GetReconnectsTotal() != 0 {
		t.Fatal(connected)
	}
}

func TestHealthTray(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := &fakeUpdater{checkResult: &CheckResult{Tray: &UpdateInfo{Version: "2.6.0"}}}
		d := New(
			Config{Version: "2.6.0", TrayBinaryPath: "private-name"},
			nil,
			nil,
			nil,
			newFakeWSClient(),
			nil,
			u,
			nil,
		)
		observed := "2.5.4"
		go d.probeTray(t.Context(), func() string { return observed })
		synctest.Wait()
		first := d.healthReport(time.Now())
		if d.health.trayVersion != "2.5.4" || first.TrayUpdate != nil {
			t.Fatal(first)
		}
		observed = "local-build"
		d.startCheck(t.Context(), &pb.SourceUpdateAvailable{Version: "private-hint"})
		d.waitForUpdates()
		if d.health.tray.current.stage != 0 {
			t.Fatal("invalid release notice triggered tray work")
		}
		d.startCheck(t.Context(), &pb.SourceUpdateAvailable{Version: "2.6.0"})
		d.waitForUpdates()
		synctest.Wait()
		time.Sleep(time.Minute)
		second := d.healthReport(time.Now())
		if second == nil || second.DaemonUpdate.GetStage() != pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_IDLE ||
			second.TrayVersion != nil ||
			d.health.tray.current.stage != pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_INSTALLED ||
			d.health.trayVersion != "" {
			t.Fatal(second)
		}
		if runtime.GOOS == "windows" {
			if first.GetTrayVersion() != "2.5.4" || second.TrayUpdate.GetTargetVersion() != "2.6.0" {
				t.Fatal(first, second)
			}
		} else if first.TrayVersion != nil || second.TrayUpdate != nil {
			t.Fatal("tray on unsupported platform")
		}
	})
}

type healthWatcher struct {
	*fakeWatcher
	release chan struct{}
}

func (w *healthWatcher) Add(string) error {
	<-w.release
	return nil
}

func TestHealthIndependentWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("d2r")
		d := f.d
		runner := &blockingRunner{
			started: make(chan struct{}),
			release: make(chan struct{}),
			state:   f.runner.results[f.game],
		}
		watcher := &healthWatcher{newFakeWatcher(), make(chan struct{})}
		updater := &fakeUpdater{
			checkResult: &CheckResult{Daemon: &UpdateInfo{Version: "2"}},
			applyGate:   make(chan struct{}),
		}
		d.runner, d.watcher, d.updater = runner, watcher, updater
		ctx, cancel := context.WithCancel(t.Context())
		go func() { _ = d.eventLoop(ctx) }()
		synctest.Wait()
		f.event(t)
		<-runner.started
		d.scanGame(ctx, f.game, d.cfg.Games[f.game], true)
		synctest.Wait()
		d.compressionMu.Lock()
		defer d.compressionMu.Unlock()
		defer close(runner.release)
		defer close(watcher.release)
		defer close(updater.applyGate)
		defer cancel()
		sendPluginCommand(
			t,
			f.ws,
			&pb.Message{
				Payload: &pb.Message_SourceUpdateAvailable{
					SourceUpdateAvailable: &pb.SourceUpdateAvailable{Version: "2"},
				},
			},
		)
		time.Sleep(heartbeatInterval)
		synctest.Wait()
		msg := f.ws.sentProto("sourceHeartbeat", 0).GetSourceHeartbeat().GetHealth()
		// The retry tick can briefly own the ledger at that exact instant.
		// Sample again after the workers have quiesced.
		stable := d.workHealth()
		if len(updater.applyCalls) != 1 || stable.pending != 1 || time.Since(stable.oldest) != heartbeatInterval ||
			msg.GetDaemonUpdate().GetStage() != pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_INSTALLING {
			t.Fatal(msg)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		d.mu.Lock()
		busy := d.healthReport(time.Now().Add(healthInterval))
		d.mu.Unlock()
		if busy == nil || busy.PendingWork != nil || busy.WatchState != nil {
			t.Fatal("sample waited for ledger")
		}
		if countEventType(f.ws, "sourceHeartbeat") != 3 {
			t.Fatal("heartbeat waited for worker lock")
		}
	})
}

func TestHealthUpdateFailureCategories(t *testing.T) {
	for step, want := range map[UpdateError]pb.HealthCategory{
		ErrUpdateDownload:  pb.HealthCategory_HEALTH_CATEGORY_UPDATE_DOWNLOAD,
		ErrUpdateSignature: pb.HealthCategory_HEALTH_CATEGORY_UPDATE_VERIFY,
		ErrUpdateOrigin:    pb.HealthCategory_HEALTH_CATEGORY_UPDATE_VERIFY,
		ErrUpdateVersion:   pb.HealthCategory_HEALTH_CATEGORY_UPDATE_VERIFY,
		ErrUpdateChecksum:  pb.HealthCategory_HEALTH_CATEGORY_UPDATE_VERIFY,
		ErrUpdateStorage:   pb.HealthCategory_HEALTH_CATEGORY_UPDATE_INSTALL,
	} {
		if got := updateCategory(
			errors.Join(errors.New("private-name"), step),
			pb.HealthCategory_HEALTH_CATEGORY_OTHER,
		); got != want {
			t.Fatal(step, got)
		}
	}
}

type rollbackTray struct{ fakeUpdater }

func (*rollbackTray) Apply(ctx context.Context, _ *UpdateInfo, _ string) error {
	ObserveUpdateStage(ctx, pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_DOWNLOADING)
	ObserveUpdateStage(ctx, pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_VERIFIED)
	ObserveUpdateStage(ctx, pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_STAGED)
	ObserveUpdateStage(ctx, pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_INSTALLING)
	ObserveUpdateStage(ctx, pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_ROLLED_BACK)
	return ErrUpdateStorage
}

func TestHealthTrayRestoreAndCheckRetry(t *testing.T) {
	u := &rollbackTray{}
	d := New(Config{Version: "2", TrayBinaryPath: "tray"}, nil, nil, nil, newFakeWSClient(), nil, u, nil)
	u.checkErr = errors.New("private check error")
	d.checkSelfUpdate(t.Context())
	assertOutcome(t, d.healthReport(time.Now()), pb.HealthCategory_HEALTH_CATEGORY_UPDATE_CHECK, 0, 1)
	u.checkErr = nil
	u.checkResult = &CheckResult{Tray: &UpdateInfo{Version: "2"}}
	d.startCheck(t.Context(), &pb.SourceUpdateAvailable{Version: "2"})
	d.waitForUpdates()
	report := d.healthReport(time.Now().Add(healthInterval))
	assertOutcome(t, report, pb.HealthCategory_HEALTH_CATEGORY_UPDATE_CHECK, 1, 1)
	assertOutcome(t, report, pb.HealthCategory_HEALTH_CATEGORY_UPDATE_INSTALL, 0, 1)
	tray := d.health.tray.current.report(false)
	if tray.GetStage() != pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_ROLLED_BACK || tray.FailureCategory != nil ||
		report.DaemonUpdate.GetStage() != pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_IDLE {
		t.Fatal(tray, report)
	}
}

func TestHealthOwnTrayPreservesDaemonInstall(t *testing.T) {
	for name, checkErr := range map[string]error{"installed": nil, "current": ErrUpToDate, "failed": ErrUpdateSignature} {
		t.Run(name, func(t *testing.T) {
			u := &targetedUpdater{check: func(target string) (*CheckResult, error) {
				if checkErr != nil {
					return nil, checkErr
				}
				return &CheckResult{Tray: &UpdateInfo{Version: target}}, nil
			}}
			d := targetDaemon(u)
			d.cfg.TrayBinaryPath = "tray"
			d.ObserveInstallation()
			d.checkOwnTray(t.Context(), true)
			d.waitForUpdates()
			d.announceOnline(t.Context())
			report := d.healthReport(time.Now())
			if got := report.DaemonUpdate; got.GetStage() != pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_RECONNECTED ||
				got.GetTargetVersion() != d.cfg.Version {
				t.Fatalf("lost confirmed handoff during tray repair: %v", got)
			}
			tray := d.health.tray.current.report(false)
			switch {
			case checkErr == nil:
				if tray.GetStage() != pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_INSTALLED {
					t.Fatal(tray)
				}
			case errors.Is(checkErr, ErrUpToDate):
				if tray.GetStage() != pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_IDLE {
					t.Fatal(tray)
				}
			default:
				assertOutcome(t, report, pb.HealthCategory_HEALTH_CATEGORY_UPDATE_VERIFY, 0, 1)
				if tray.GetStage() != pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_FAILED ||
					tray.GetTargetVersion() != d.cfg.Version ||
					tray.GetFailureCategory() != pb.HealthCategory_HEALTH_CATEGORY_UPDATE_VERIFY {
					t.Fatal(tray)
				}
			}
		})
	}
}

func TestHealthIgnoredPollPreservesCandidateRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const candidate = "2.8.0"
		var stable string
		u := &targetedUpdater{check: func(target string) (*CheckResult, error) {
			if target == "" {
				target = stable
			}
			if target == "" {
				return nil, ErrUpToDate
			}
			return &CheckResult{Daemon: &UpdateInfo{Version: target}}, nil
		}}
		d := targetDaemon(u)
		u.applyErr = ErrUpdateStorage
		d.startCheck(t.Context(), &pb.SourceUpdateAvailable{Version: candidate})
		d.waitForUpdates()
		for _, stable = range []string{"2.6.0", ""} {
			d.checkSelfUpdate(t.Context())
			report := d.healthReport(time.Now())
			if got := report.DaemonUpdate; d.PendingVersion() != candidate || got.GetTargetVersion() != candidate ||
				got.GetStage() != pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_FAILED {
				t.Errorf("stable %q displaced pending failure: %v", stable, got)
			}
			time.Sleep(healthInterval)
		}
		u.applyErr = nil
		if _, err := d.ApplyPendingUpdate(t.Context()); err != nil {
			t.Fatal(err)
		}
		assertOutcome(t, d.healthReport(time.Now()), pb.HealthCategory_HEALTH_CATEGORY_UPDATE_INSTALL, 1, 1)
	})
}
