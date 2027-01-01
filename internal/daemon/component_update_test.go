package daemon

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

func TestComponentPushUsesCheckedPair(t *testing.T) {
	ws := newFakeWSClient()
	u := &fakeUpdater{
		checkResult: &CheckResult{
			Daemon: &UpdateInfo{Version: "2", URL: "verified"},
			Tray:   &UpdateInfo{Version: "2", URL: "verified tray"},
		},
	}
	d := New(
		Config{Version: "1", BinaryPath: "daemon", TrayBinaryPath: "tray"},
		nil,
		nil,
		nil,
		ws,
		nil,
		u,
		testLogger(),
	)
	d.exitFunc = func(int) {}
	msg, err := proto.Marshal(
		&pb.Message{
			Payload: &pb.Message_SourceUpdateAvailable{
				SourceUpdateAvailable: &pb.SourceUpdateAvailable{Version: "2", Url: "ignored"},
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	d.handleCommand(t.Context(), msg)
	d.waitForUpdates()
	targets := map[string]string{}
	for _, call := range u.applyCalls {
		targets[call.BinaryPath] = call.Info.URL
	}
	if len(u.applyCalls) != 2 || targets["daemon"] != "verified" || targets["tray"] != "verified tray" {
		t.Errorf("expected verified pair, got %+v", u.applyCalls)
	}
}

func TestComponentLaunchFailureKeepsDaemon(t *testing.T) {
	for _, tray := range []string{"", "tray"} {
		t.Run("with-"+tray, func(t *testing.T) {
			ws := newFakeWSClient()
			u := &fakeUpdater{}
			d := New(
				Config{Version: "1", BinaryPath: "daemon", TrayBinaryPath: tray},
				nil,
				nil,
				nil,
				ws,
				nil,
				u,
				testLogger(),
			)
			d.exitFunc = func(int) { t.Error("exited on launch failure") }
			d.SetRestartFunc(func(string, string) error { return errors.New("cannot launch") })
			d.StorePendingUpdate(&CheckResult{Daemon: &UpdateInfo{Version: "2"}})
			_, _ = d.ApplyPendingUpdate(t.Context())
			events := ws.sentEventTypes()
			if d.PendingVersion() != "2" || !slices.Contains(events, "sourceUpdateFailed") ||
				slices.Contains(events, "sourceOffline") {
				t.Errorf("pending %q events %v", d.PendingVersion(), events)
			}
		})
	}
}

func TestComponentTrayOnlyPoll(t *testing.T) {
	ws := newFakeWSClient()
	u := &fakeUpdater{checkResult: &CheckResult{Tray: &UpdateInfo{Version: "1"}}}
	d := New(Config{Version: "1", TrayBinaryPath: "tray"}, nil, nil, nil, ws, nil, u, testLogger())
	d.exitFunc = func(int) { t.Error("tray-only repair terminated daemon") }
	d.checkSelfUpdate(t.Context())
	if d.PendingVersion() != "1" {
		t.Error("tray repair missing")
	}
	if handled, err := d.ApplyPendingUpdate(
		t.Context(),
	); !handled || err != nil || d.PendingVersion() != "" ||
		d.Status().UpdateFailure != "" {
		t.Fatalf(
			"tray repair: handled=%t err=%v pending=%q failure=%q",
			handled,
			err,
			d.PendingVersion(),
			d.Status().UpdateFailure,
		)
	}
	if len(u.applyCalls) != 1 || u.applyCalls[0].BinaryPath != "tray" {
		t.Errorf("unexpected repairs %+v", u.applyCalls)
	}
}

func TestComponentCheckFailureVisible(t *testing.T) {
	ws := newFakeWSClient()
	d := New(
		Config{Version: "1"},
		nil,
		nil,
		nil,
		ws,
		nil,
		&fakeUpdater{checkErr: errors.New("bad signature")},
		testLogger(),
	)
	d.checkSelfUpdate(t.Context())
	if !slices.Contains(ws.sentEventTypes(), "sourceUpdateFailed") {
		t.Error("silent check failure")
	}
}

func TestComponentPartialFailureRemainsVisible(t *testing.T) {
	ws := newFakeWSClient()
	u := &trayFailFakeUpdater{}
	d := New(
		Config{Version: "0.1.0", BinaryPath: "daemon", TrayBinaryPath: "/usr/local/bin/savecraft-tray"},
		nil,
		nil,
		nil,
		ws,
		nil,
		u,
		testLogger(),
	)
	checkRestart := recordUpdateRestart(t, d, ws, d.cfg)
	const release = "0.2.0"
	pair := &CheckResult{Daemon: &UpdateInfo{Version: release}, Tray: &UpdateInfo{Version: release}}
	d.StorePendingUpdate(pair)
	if handled, err := d.ApplyPendingUpdate(t.Context()); !handled || !errors.Is(err, ErrUpdateStorage) {
		t.Errorf("missing tray failure: handled %t, err %v", handled, err)
	}
	want := []applyCall{
		{Info: pair.Daemon, BinaryPath: d.cfg.BinaryPath},
		{Info: pair.Tray, BinaryPath: d.cfg.TrayBinaryPath},
	}
	if !slices.Equal(u.applyCalls, want) {
		t.Fatalf("expected daemon and failing tray attempts, got %+v", u.applyCalls)
	}
	checkRestart()
	if d.Status().UpdateFailure == "" || d.PendingVersion() != release ||
		!slices.Contains(ws.sentEventTypes(), "sourceUpdateFailed") {
		t.Error("missing tray failure")
	}
	inherited := d.Handoff()
	if inherited.DaemonVersion != release || inherited.TrayVersion != release {
		t.Fatalf("handoff %+v", inherited)
	}
	retry := &fakeUpdater{checkResult: &CheckResult{Tray: &UpdateInfo{Version: release, URL: "checked again"}}}
	cfg := d.cfg
	cfg.Version = release
	d = New(cfg, nil, nil, nil, newFakeWSClient(), nil, retry, testLogger())
	inherited.DaemonVersion = ""
	d.RestoreUpdates(t.Context(), inherited, nil)
	if d.PendingVersion() != release || d.Status().UpdateFailure == "" {
		t.Fatal("failure lost on replacement")
	}
	if _, err := d.ApplyPendingUpdate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(retry.applyCalls) != 1 || retry.applyCalls[0].BinaryPath != d.cfg.TrayBinaryPath ||
		retry.applyCalls[0].Info.URL != "checked again" ||
		d.PendingVersion() != "" ||
		d.Status().UpdateFailure != "" {
		t.Error("retry did not resolve only the tray")
	}
}

func TestComponentRecoveredStartReportedOnConnect(t *testing.T) {
	ws := newFakeWSClient()
	d := New(Config{Version: "1"}, nil, nil, nil, ws, nil, nil, testLogger())
	d.RestoreUpdates(t.Context(), UpdateRecovery{DaemonVersion: "2"}, errors.New("details only for local log"))
	if d.Status().UpdateFailure == "" || len(ws.sentEventTypes()) != 0 {
		t.Fatal("lost local startup failure or sent before connect")
	}
	d.announceOnline(t.Context())
	if msg := ws.sentProto(
		"sourceUpdateFailed",
		0,
	); msg == nil ||
		msg.GetSourceUpdateFailed().Version != "2" || msg.GetSourceUpdateFailed().Message != startupFailure {
		t.Fatal("missing startup failure on reconnect")
	}
}

func TestComponentPushKeepsLoopResponsive(t *testing.T) {
	ws := newFakeWSClient()
	ws.manualConnect = true
	u := &fakeUpdater{checkResult: &CheckResult{Tray: &UpdateInfo{Version: "2"}}, applyGate: make(chan struct{})}
	d := New(
		Config{ConfigDir: t.TempDir(), Version: "1", TrayBinaryPath: "tray"},
		&fakeFS{},
		newFakeWatcher(),
		&fakeRunner{},
		ws,
		&fakePluginManager{},
		u,
		testLogger(),
	)
	if d.configDir == defaultConfigDir() {
		t.Fatal("readiness must use a disposable game cache")
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	defer func() {
		close(u.applyGate)
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		if len(u.applyCalls) != 1 {
			t.Errorf("applies = %d", len(u.applyCalls))
		}
	}()
	msg, err := proto.Marshal(
		&pb.Message{
			Payload: &pb.Message_SourceUpdateAvailable{SourceUpdateAvailable: &pb.SourceUpdateAvailable{Version: "2"}},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	ws.receive(msg)
	waitFor(t, func() bool { u.mu.Lock(); defer u.mu.Unlock(); return len(u.applyCalls) == 1 })
	ws.receive(msg)
	waitFor(t, func() bool { return len(ws.messages) == 0 })
	ws.signalConnected()
	waitFor(t, func() bool { return slices.Contains(ws.sentEventTypes(), "sourceOnline") })
}

func TestComponentRecoveredReleaseDefersPush(t *testing.T) {
	u := &fakeUpdater{checkResult: &CheckResult{Daemon: &UpdateInfo{Version: "2"}}}
	d := New(Config{Version: "1"}, nil, nil, nil, newFakeWSClient(), nil, u, testLogger())
	stops := 0
	d.SetUpdateShutdown(func() { stops++ })
	d.RestoreUpdates(t.Context(), UpdateRecovery{DaemonVersion: "2"}, errors.New("no readiness"))
	for range 2 {
		d.startCheck(t.Context(), &pb.SourceUpdateAvailable{Version: "2"})
		d.waitForUpdates()
	}
	if stops != 0 || len(u.applyCalls) != 0 || d.PendingVersion() != "2" || d.Status().UpdateFailure == "" {
		t.Fatal("repeat shutdown or lost retry")
	}
	if _, err := d.ApplyPendingUpdate(t.Context()); err != nil || stops != 1 {
		t.Fatalf("manual retry: %v stops %d", err, stops)
	}
}

func TestComponentManualRestartWaitsForTrayOffRequest(t *testing.T) {
	u := &fakeUpdater{applyGate: make(chan struct{})}
	d := New(Config{Version: "1", TrayBinaryPath: "tray"}, nil, nil, nil, newFakeWSClient(), nil, u, testLogger())
	d.StorePendingUpdate(&CheckResult{Tray: &UpdateInfo{Version: "1"}})
	restart := make(chan struct{}, 1)
	plain := func() error {
		select {
		case restart <- struct{}{}:
			return nil
		default:
			return errors.New("duplicate restart")
		}
	}
	accepted := make(chan error, 1)
	go func() { accepted <- d.RequestRestart(t.Context(), plain) }()
	defer func() {
		if u.applyGate != nil {
			close(u.applyGate)
		}
	}()
	waitFor(t, func() bool { return len(accepted) > 0 })
	if err := <-accepted; err != nil {
		t.Fatal(err)
	}
	if err := d.RequestRestart(t.Context(), plain); !errors.Is(err, errUpdateBusy) || len(restart) != 0 {
		t.Fatalf("overlapping restart: %v", err)
	}
	close(u.applyGate)
	d.waitForUpdates()
	u.applyGate = nil
	if len(restart) != 1 || len(u.applyCalls) != 1 || d.Status().UpdateFailure != "" {
		t.Fatal("tray-only manual update consumed restart")
	}
}

func TestComponentTrayCheckFailure(t *testing.T) {
	for _, mode := range []string{"push", "poll", "repair", "combined retry"} {
		t.Run(mode, func(t *testing.T) {
			failure := &TrayCheckError{Version: "2", Cause: ErrUpdateVersion}
			u := &fakeUpdater{checkErr: failure}
			cfg := Config{Version: "1", BinaryPath: "daemon", TrayBinaryPath: "tray"}
			if mode == "repair" {
				cfg.Version = "2"
			} else {
				u.checkResult = &CheckResult{Daemon: &UpdateInfo{Version: "2"}}
			}
			ws := newFakeWSClient()
			d := New(cfg, nil, nil, nil, ws, nil, u, testLogger())
			stops := 0
			d.SetUpdateShutdown(func() { stops++ })
			var notice *pb.SourceUpdateAvailable
			if mode == "push" {
				notice = &pb.SourceUpdateAvailable{Version: "2"}
			}
			d.startCheck(t.Context(), notice)
			d.waitForUpdates()
			if d.PendingVersion() != "2" || !strings.Contains(d.Status().UpdateFailure, "tray") {
				t.Fatalf("missing tray status: %+v", d.Status())
			}
			msg := ws.sentProto("sourceUpdateFailed", 0)
			if msg == nil || msg.GetSourceUpdateFailed().Version != "2" {
				t.Fatal("missing component failure event")
			}
			if mode == "repair" {
				if handled, err := d.ApplyPendingUpdate(
					t.Context(),
				); !handled || !errors.Is(err, failure) ||
					len(u.applyCalls) != 0 {
					t.Fatalf("blocked retry: %t %v", handled, err)
				}
				u.checkErr = nil
				u.checkResult = &CheckResult{Tray: &UpdateInfo{Version: "2"}}
				if _, err := d.ApplyPendingUpdate(
					t.Context(),
				); err != nil || len(u.applyCalls) != 1 || u.applyCalls[0].BinaryPath != "tray" || d.PendingVersion() != "" || d.Status().UpdateFailure != "" ||
					stops != 0 {
					t.Fatalf("retry: %v %+v", err, u.applyCalls)
				}
				return
			}
			if mode == "combined retry" {
				// The journal becomes readable before the user clicks Retry.
				u.checkErr = nil
				u.checkResult = &CheckResult{
					Daemon: &UpdateInfo{Version: "2", URL: "fresh daemon"},
					Tray:   &UpdateInfo{Version: "2", URL: "fresh tray"},
				}
				if err := d.RequestRestart(t.Context(), func() error {
					t.Error("plain restart instead of update")
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				d.waitForUpdates()
				targets := map[string]string{}
				for _, call := range u.applyCalls {
					targets[call.BinaryPath] = call.Info.URL
				}
				if len(u.applyCalls) != 2 || targets["daemon"] != "fresh daemon" || targets["tray"] != "fresh tray" {
					t.Fatalf("expected both fresh components, got %+v", targets)
				}
				if stops != 1 || d.Handoff().TrayVersion != "" || d.Status().UpdateFailure != "" ||
					d.PendingVersion() != "" {
					t.Fatalf("stops %d, handoff %+v, failure %q", stops, d.Handoff(), d.Status().UpdateFailure)
				}
				return
			}
			if mode == "poll" {
				if stops != 0 {
					t.Fatal("ignored grace period")
				}
				if handled, err := d.ApplyPendingUpdate(t.Context()); !handled || !errors.Is(err, failure) {
					t.Fatalf("partial result: %t %v", handled, err)
				}
			}
			if stops != 1 || len(u.applyCalls) != 1 || u.applyCalls[0].BinaryPath != "daemon" ||
				d.Handoff().TrayVersion != "2" ||
				d.PendingVersion() != "2" {
				t.Fatalf("lost partial handoff: %+v %+v", d.Handoff(), u.applyCalls)
			}
		})
	}
}

func TestComponentFailedPublicationNeverReady(t *testing.T) {
	ws := newFakeWSClient()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	d := New(Config{ConfigDir: t.TempDir()}, &fakeFS{}, newFakeWatcher(), &fakeRunner{}, ws, nil, nil, testLogger())
	failure := errors.New("publication denied")
	d.SetReadyFunc(func() error { return failure })
	d.SetLinkCallbacks(LinkCallbacks{OnReady: func() {
		cancel()
		t.Error("reported ready before failed publication")
	}})
	if err := d.Run(ctx); !errors.Is(err, failure) {
		t.Fatal(err)
	}
}

func TestTrayCheckRestart(t *testing.T) {
	for _, version := range []string{"2", ""} {
		t.Run("release-"+version, func(t *testing.T) {
			ctx := t.Context()
			u := &fakeUpdater{checkErr: &TrayCheckError{Version: version, Cause: errors.New("private-path")}}
			d := New(
				Config{Version: "2", TrayBinaryPath: "tray"},
				nil,
				nil,
				nil,
				newFakeWSClient(),
				nil,
				u,
				testLogger(),
			)
			d.checkSelfUpdate(ctx)
			api := localapi.NewServer("127.0.0.1:0", nil)
			api.SetState(localapi.StateRunning)
			api.SetUpdateStatusFunc(d.UpdateStatus)
			restarts := 0
			api.SetRestartFunc(func() error {
				return d.RequestRestart(ctx, func() error { restarts++; return nil })
			})
			if err := api.Start("2"); err != nil {
				t.Fatal(err)
			}
			defer api.Shutdown(ctx)
			base := "http://" + api.Addr()
			client := localapi.NewClient(base)
			checkBoot := func(failed bool) {
				t.Helper()
				b, err := client.Boot(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if failed {
					if !strings.Contains(b.UpdateFailure, "tray") ||
						strings.Contains(b.UpdateFailure, "private-path") ||
						b.PendingVersion != version {
						t.Errorf("missing or unsafe tray failure: %+v", b)
					}
				} else if b.UpdateFailure != "" || b.PendingVersion != "" {
					t.Errorf("stale status: %+v", b)
				}
			}
			checkBoot(true)
			for attempt := 1; attempt <= 2; attempt++ {
				if err := client.Restart(ctx); err != nil {
					t.Fatal(err)
				}
				d.waitForUpdates()
				if restarts != attempt || len(u.applyCalls) != 0 || d.Handoff().TrayVersion != version {
					t.Fatalf("restart count %d, installs %+v, handoff %+v", restarts, u.applyCalls, d.Handoff())
				}
				checkBoot(true)
			}
			u.checkErr = nil
			u.checkResult = &CheckResult{Tray: &UpdateInfo{Version: "2", URL: "fresh"}}
			if err := client.Restart(ctx); err != nil {
				t.Fatal(err)
			}
			d.waitForUpdates()
			if restarts != 3 || len(u.applyCalls) != 1 || d.Handoff().TrayVersion != "" ||
				u.applyCalls[0].BinaryPath != "tray" ||
				u.applyCalls[0].Info.URL != "fresh" {
				t.Fatalf("restart count %d, repairs %+v", restarts, u.applyCalls)
			}
			checkBoot(false)
		})
	}
}

type heldRelease struct {
	first *CheckResult
	fakeUpdater
	checks int
	resume chan struct{}
}

func (u *heldRelease) Check(ctx context.Context, current, platform string) (*CheckResult, error) {
	u.checks++
	if u.checks == 1 {
		<-u.resume
		if u.first != nil {
			return u.first, nil
		}
		return nil, ErrUpToDate
	}
	return u.fakeUpdater.Check(ctx, current, platform)
}

func TestComponentPushDuringCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := &heldRelease{resume: make(chan struct{})}
		d := New(Config{Version: "1"}, nil, nil, nil, newFakeWSClient(), nil, u, testLogger())
		stops := 0
		d.SetUpdateShutdown(func() { stops++ })
		d.startCheck(t.Context(), nil)
		synctest.Wait()
		u.checkResult = &CheckResult{Daemon: &UpdateInfo{Version: "2"}}
		msg, err := proto.Marshal(&pb.Message{Payload: &pb.Message_SourceUpdateAvailable{
			SourceUpdateAvailable: &pb.SourceUpdateAvailable{Version: "2"},
		}})
		if err != nil {
			t.Fatal(err)
		}
		for range 3 {
			d.handleCommand(t.Context(), msg)
		}
		close(u.resume)
		d.waitForUpdates()
		if u.checks != 2 || len(u.applyCalls) != 1 || u.applyCalls[0].Info.Version != "2" || stops != 1 {
			t.Fatalf("checks %d, applied %+v, stops %d", u.checks, u.applyCalls, stops)
		}
	})
}

func TestComponentLaunchReplay(t *testing.T) {
	for _, retry := range []string{"timer", "manual", "new release"} {
		t.Run(retry, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				u := &fakeUpdater{checkResult: &CheckResult{Daemon: &UpdateInfo{Version: "2"}}}
				d := New(Config{Version: "1"}, nil, nil, nil, newFakeWSClient(), nil, u, testLogger())
				d.SetRestartFunc(func(string, string) error { return errors.New("launch failed") })
				push := func() {
					d.startCheck(t.Context(), &pb.SourceUpdateAvailable{Version: u.checkResult.Daemon.Version})
					d.waitForUpdates()
				}
				push()
				for range 2 {
					time.Sleep(time.Second)
					push()
				}
				if len(u.applyCalls) != 1 || d.PendingVersion() != "2" || d.Status().UpdateFailure == "" {
					t.Fatalf("replayed failed launch or lost retry: %+v", u.applyCalls)
				}
				want := "2"
				switch retry {
				case "timer":
					time.Sleep(autoApplyGracePeriod - 2*time.Second)
					synctest.Wait()
				case "manual":
					_, _ = d.ApplyPendingUpdate(t.Context())
				case "new release":
					want = "3"
					u.checkResult = &CheckResult{Daemon: &UpdateInfo{Version: want}}
					push()
				}
				if len(u.applyCalls) != 2 || u.applyCalls[1].Info.Version != want {
					t.Fatalf("missing %s retry: %+v", retry, u.applyCalls)
				}
			})
		})
	}
}

func TestComponentDuplicateDuringPush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := &heldRelease{resume: make(chan struct{}), first: &CheckResult{Tray: &UpdateInfo{Version: "2"}}}
		u.checkResult = u.first
		d := New(Config{Version: "2", TrayBinaryPath: "tray"}, nil, nil, nil, newFakeWSClient(), nil, u, testLogger())
		notice := &pb.SourceUpdateAvailable{Version: "2"}
		d.startCheck(t.Context(), notice)
		synctest.Wait()
		d.startCheck(t.Context(), notice)
		close(u.resume)
		d.waitForUpdates()
		if u.checks != 1 || len(u.applyCalls) != 1 {
			t.Fatalf("duplicate ran %d checks and %d installs", u.checks, len(u.applyCalls))
		}
	})
}

func TestComponentTrayUnavailableAfterFailure(t *testing.T) {
	u := &fakeUpdater{checkErr: &TrayCheckError{Version: "2", Cause: errors.New("no tray")}}
	d := New(Config{Version: "2", TrayBinaryPath: "tray"}, nil, nil, nil, newFakeWSClient(), nil, u, testLogger())
	d.RestoreUpdates(t.Context(), UpdateRecovery{TrayVersion: "2"}, nil)
	d.checkSelfUpdate(t.Context())
	if version, failure := d.UpdateStatus(); version != "2" || !strings.Contains(failure, "tray") {
		t.Fatalf("lost failed repair: %q %q", version, failure)
	}
	u.checkErr = nil
	u.checkResult = &CheckResult{Tray: &UpdateInfo{Version: "2"}}
	if handled, err := d.ApplyPendingUpdate(t.Context()); !handled || err != nil || len(u.applyCalls) != 1 {
		t.Fatalf("manual repair: %t %v %+v", handled, err, u.applyCalls)
	}
	if version, failure := d.UpdateStatus(); version != "" || failure != "" {
		t.Fatalf("failed to clear repaired tray: %q %q", version, failure)
	}
}

func (u *fakeUpdater) CheckVersion(ctx context.Context, current, platform, _ string) (*CheckResult, error) {
	return u.Check(ctx, current, platform)
}

func (u *trayFailFakeUpdater) CheckVersion(ctx context.Context, current, platform, _ string) (*CheckResult, error) {
	return u.Check(ctx, current, platform)
}

func (u *heldRelease) CheckVersion(ctx context.Context, current, platform, _ string) (*CheckResult, error) {
	return u.Check(ctx, current, platform)
}
