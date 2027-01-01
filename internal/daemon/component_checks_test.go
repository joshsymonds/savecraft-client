package daemon

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

type targetedUpdater struct {
	fakeUpdater
	checks []string
	check  func(string) (*CheckResult, error)
}

func (u *targetedUpdater) Check(context.Context, string, string) (*CheckResult, error) {
	u.checks = append(u.checks, "")
	return u.check("")
}

func (u *targetedUpdater) CheckVersion(_ context.Context, current, platform, target string) (*CheckResult, error) {
	if current != "2.5.4" || platform != runtime.GOOS+"-"+runtime.GOARCH {
		return nil, errors.New("incorrect check parameters")
	}
	u.checks = append(u.checks, target)
	return u.check(target)
}

func targetDaemon(u *targetedUpdater) *Daemon {
	return New(Config{Version: "2.5.4", BinaryPath: "daemon"}, nil, nil, nil, newFakeWSClient(), nil, u, testLogger())
}

func TestTargetNoticesDuringCheck(t *testing.T) {
	for _, first := range []string{"", "2.5.7"} {
		t.Run("active-"+first, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := make(chan struct{})
				u := &targetedUpdater{check: func(target string) (*CheckResult, error) {
					<-gate
					switch target {
					case "":
						return nil, ErrUpToDate
					case "9.9.9":
						return nil, errors.New("no platform")
					default:
						return &CheckResult{Daemon: &UpdateInfo{Version: target}}, nil
					}
				}}
				d := targetDaemon(u)
				socket := &rotatingConnection{newFakeWSClient(), 1}
				d.ws = socket
				queue := func(v string) {
					if v == "" {
						d.startCheck(t.Context(), nil)
						return
					}
					d.dispatchCommand(
						t.Context(),
						socket.Session(),
						&pb.Message{Payload: &pb.Message_SourceUpdateAvailable{
							SourceUpdateAvailable: &pb.SourceUpdateAvailable{Version: v},
						}},
					)
				}
				queue(first)
				synctest.Wait()
				socket.generation++
				for _, v := range []string{"2.5.7", "9.9.9", "2.5.10", "2.5.9", "2.5.10"} {
					queue(v)
				}
				close(gate)
				d.waitForUpdates()
				if socket.sentProto("sourceUpdateStarted", 0) == nil {
					t.Fatal("lost queued update reply after reconnect")
				}
				if !slices.Equal(u.checks, []string{first, "9.9.9", "2.5.10"}) ||
					len(u.applyCalls) != 1 || u.applyCalls[0].Info.Version != "2.5.10" {
					t.Fatalf("checks %q installs %+v", u.checks, u.applyCalls)
				}
			})
		})
	}
}

func TestTargetFailureDoesNotConsumeStablePoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		u := &targetedUpdater{check: func(target string) (*CheckResult, error) {
			if target == "" {
				return &CheckResult{Daemon: &UpdateInfo{Version: "2.6.0"}}, nil
			}
			<-gate
			return nil, errors.New("missing signature")
		}}
		d := targetDaemon(u)
		notice := &pb.SourceUpdateAvailable{Version: "2.7.0"}
		d.startCheck(t.Context(), notice)
		synctest.Wait()
		for range 3 {
			d.startCheck(t.Context(), notice)
			d.startCheck(t.Context(), nil)
		}
		close(gate)
		d.waitForUpdates()
		d.startCheck(t.Context(), notice)
		d.waitForUpdates()
		if !slices.Equal(u.checks, []string{"2.7.0", ""}) || len(u.applyCalls) != 0 ||
			d.PendingVersion() != "2.6.0" {
			t.Fatalf("checks %q pending %q applies %+v", u.checks, d.PendingVersion(), u.applyCalls)
		}
		time.Sleep(autoApplyGracePeriod)
		synctest.Wait()
		if len(u.applyCalls) != 1 || u.applyCalls[0].Info.Version != "2.6.0" {
			t.Fatalf("lost stable automatic install: %+v", u.applyCalls)
		}
	})
}

func TestTargetRetrySurvivesOlderOffers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		u := &targetedUpdater{check: func(target string) (*CheckResult, error) {
			if target == "" {
				<-gate
				target = "2.5.6"
			}
			return &CheckResult{Daemon: &UpdateInfo{Version: target}}, nil
		}}
		d := targetDaemon(u)
		u.applyErr = ErrUpdateStorage
		d.startCheck(t.Context(), &pb.SourceUpdateAvailable{Version: "2.8.0"})
		d.waitForUpdates()
		u.applyErr = nil
		d.startCheck(t.Context(), &pb.SourceUpdateAvailable{Version: "2.7.0"})
		d.startCheck(t.Context(), nil)
		synctest.Wait()
		time.Sleep(autoApplyGracePeriod)
		synctest.Wait()
		if d.PendingVersion() != "2.8.0" || len(u.applyCalls) != 1 {
			t.Fatal("lost newer pending offer or installed during active check")
		}
		close(gate)
		d.waitForUpdates()
		if !slices.Equal(u.checks, []string{"2.8.0", ""}) || len(u.applyCalls) != 2 ||
			u.applyCalls[1].Info.Version != "2.8.0" || d.PendingVersion() != "" {
			t.Fatalf("checks %q installs %+v pending %q", u.checks, u.applyCalls, d.PendingVersion())
		}
	})
}

func TestTargetBoundsAndReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := &targetedUpdater{check: func(string) (*CheckResult, error) { return nil, errors.New("unsupported") }}
		d := targetDaemon(u)
		queue := func(v string) { d.startCheck(t.Context(), &pb.SourceUpdateAvailable{Version: v}) }
		for _, bad := range []string{"", "2.5.3", "2.5.4", "dev", "3..1", "3.0?x", "v3", "3/../4",
			"3%2f4", "3.4\n", strings.Repeat("9", 19), strings.Repeat("9.", 16) + "1"} {
			queue(bad)
		}
		d.waitForUpdates()
		if len(u.checks) != 0 {
			t.Fatalf("unexpected fetches %q", u.checks)
		}
		for range 2 {
			for i := range 1000 {
				queue(fmt.Sprintf("3.0.%d", i))
			}
			d.waitForUpdates()
		}
		if len(u.checks) != maxUpdateTargets || len(d.recentUpdates) != maxUpdateTargets {
			t.Fatalf("checks %d remembered %d", len(u.checks), len(d.recentUpdates))
		}
		time.Sleep(time.Minute)
		queue("3.0.0")
		d.waitForUpdates()
		if len(u.checks) != maxUpdateTargets+1 {
			t.Fatal("replay window prevented recovery")
		}
	})
}

func TestRetryResolvesOriginalManifest(t *testing.T) {
	for _, target := range []string{"", "2.7.0"} {
		t.Run("target-"+target, func(t *testing.T) {
			broken := true
			u := &targetedUpdater{check: func(string) (*CheckResult, error) {
				if broken {
					return nil, &TrayCheckError{Version: "2.7.0", Cause: ErrUpdateStorage}
				}
				return &CheckResult{Daemon: &UpdateInfo{Version: "2.7.0"}}, nil
			}}
			d := targetDaemon(u)
			d.cfg.TrayBinaryPath = "tray"
			var notice *pb.SourceUpdateAvailable
			if target != "" {
				notice = &pb.SourceUpdateAvailable{Version: target}
			}
			d.startCheck(t.Context(), notice)
			d.waitForUpdates()
			broken = false
			if _, err := d.ApplyPendingUpdate(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(u.checks, []string{target, target}) || len(u.applyCalls) != 1 {
				t.Fatalf("checks %q installs %+v", u.checks, u.applyCalls)
			}
		})
	}
}
