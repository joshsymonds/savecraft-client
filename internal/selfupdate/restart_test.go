package selfupdate

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/selfupdate/handoff"
)

// The fixture uses private pipes, files and disposable copies only.
func TestMain(m *testing.M) {
	mode := os.Getenv("SAVECRAFT_TEST_REPLACEMENT")
	if mode == "" {
		os.Exit(m.Run())
	}
	if mode == "stall" {
		if os.WriteFile(os.Getenv("SAVECRAFT_TEST_PATH"), nil, 0o600) != nil {
			os.Exit(10)
		}
		time.Sleep(4 * time.Second)
	}
	child, err := handoff.Await()
	if err != nil {
		os.Exit(1)
	}
	if !child {
		if err = os.WriteFile(os.Getenv("SAVECRAFT_TEST_RELAUNCH"), []byte("restarted"), 0o600); err != nil {
			os.Exit(4)
		}
		os.Exit(0)
	}
	if mode == "fail" {
		os.Exit(1)
	}
	if mode == "lost-ack" {
		// Read the final release but exit without acknowledging it.
		var signal [1]byte
		if _, err = os.Stdout.Write([]byte("R")); err != nil {
			os.Exit(6)
		}
		if _, err = os.Stdin.Read(signal[:]); err != nil || signal[0] != 'C' {
			os.Exit(7)
		}
		os.Exit(0)
	}
	if mode == "broken-release" {
		// Initialization finished, but no process can accept the final release.
		if os.Stdin.Close() != nil {
			os.Exit(5)
		}
	}
	inherited := InheritLifetime()
	if ConfirmDaemon() != nil {
		os.Exit(2)
	}
	if mode == "middle" || mode == "last" {
		os.Exit(runGeneration(mode, inherited))
	}
	os.Exit(0)
}

func installFixture(t *testing.T, mode string) string {
	t.Helper()
	t.Setenv("SAVECRAFT_TEST_REPLACEMENT", mode)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	target := filepath.Join(t.TempDir(), "O'Brien fixture.exe")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = stageCopy(exe, target); err != nil {
		t.Fatal(err)
	}
	seedPrevious(t, target)
	return target
}

func seedPrevious(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("old"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func assertPrevious(t *testing.T, path string) {
	t.Helper()
	if data, err := os.ReadFile(path); err != nil || string(data) != "old" {
		t.Fatalf("lost working image (%d bytes): %v", len(data), err)
	}
}

func assertHandoffClean(t *testing.T, target string) {
	t.Helper()
	for _, path := range []string{target + rollbackSuffix, target + stageSuffix} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("abandoned file %q: %v", path, err)
		}
	}
}

func TestComponentInterruptedPublish(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon")
	seedPrevious(t, path)
	source := filepath.Join(t.TempDir(), "download")
	// Force the real replacement path to fail at staging. Neither the live
	// image nor an unexpected directory in the staging slot may be removed.
	if err := os.WriteFile(source, []byte("candidate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+stageSuffix, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := replaceBinary(source, path); err == nil {
		t.Fatal("published without staging")
	}
	assertPrevious(t, path)
	if err := os.Remove(path + stageSuffix); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"abandoned", "retry"} {
		if err := os.WriteFile(source, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := stageCopy(source, path); err != nil {
			t.Fatal(err)
		}
		assertPrevious(t, path)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 2 {
		t.Fatalf("staging leaked files: %v %v", entries, err)
	}
	if err = replaceBinary(source, path); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "retry" {
		t.Fatalf("retry: %q %v", data, err)
	}
}

func TestComponentLauncherFailureRestoresDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.exe")
	seedPrevious(t, path)
	if err := os.WriteFile(path+stageSuffix, []byte("invalid image"), 0o700); err != nil {
		t.Fatal(err)
	}
	var r Restart
	if err := r.Prepare(path, true); err == nil {
		t.Fatal("prepared unusable binary")
	}
	if retry, err := r.Finish(); retry || err != nil {
		t.Fatalf("unexpected handoff: %t %v", retry, err)
	}
	assertPrevious(t, path)
}

func assertTargetUnlocked(t *testing.T, path string) {
	t.Helper()
	unlock, err := lockTarget(path)
	if err != nil {
		t.Fatalf("stage still locked after failed handoff: %v", err)
	}
	unlock()
}

func TestComponentBrokenRelease(t *testing.T) {
	for _, mode := range []string{"broken-release", "lost-ack"} {
		t.Run(mode, func(t *testing.T) {
			path := installFixture(t, mode)
			var r Restart
			if err := r.Prepare(path, true); err != nil {
				t.Fatal(err)
			}
			recoverDaemon, err := r.Finish()
			if !recoverDaemon || !errors.Is(err, errRolledBack) {
				t.Fatalf("expected release failure after publication, got %t %v", recoverDaemon, err)
			}
			if mode == "lost-ack" && !errors.Is(err, io.EOF) {
				t.Fatalf("expected EOF awaiting acceptance: %v", err)
			}
			if mode == "broken-release" {
				if pipeErr, ok := errors.AsType[*os.PathError](err); !ok || pipeErr.Op != "write" {
					t.Fatalf("expected failed release write: %v", err)
				}
			}
			assertPrevious(t, path)
			assertTargetUnlocked(t, path)
		})
	}
}

func TestComponentFinalRenameFailure(t *testing.T) {
	path := installFixture(t, "ready")
	var r Restart
	if err := r.Prepare(path, true); err != nil {
		t.Fatal(err)
	}
	// The fixture is already mapped and can still signal readiness.
	if err := publish(path+stageSuffix, path+".moved"); err != nil {
		r.child.Abort()
		t.Fatal(err)
	}
	assertPrevious(t, path)
	retry, err := r.Finish()
	rename, ok := errors.AsType[*os.LinkError](err)
	if !retry || errors.Is(err, errRolledBack) || !ok || !errors.Is(rename, os.ErrNotExist) ||
		rename.Old != path+stageSuffix || rename.New != path {
		t.Fatalf("expected failed rename after readiness, got %t %v", retry, err)
	}
	assertPrevious(t, path)
	assertTargetUnlocked(t, path)
	assertHandoffClean(t, path)
}

func TestComponentDaemonReadiness(t *testing.T) {
	for _, mode := range []string{"fail", "ready", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			path := installFixture(t, mode)
			var r Restart
			if err := r.Prepare(path, true); err != nil {
				t.Fatal(err)
			}
			assertPrevious(t, path)
			if err := r.Prepare(path, true); err == nil {
				t.Error("duplicate accepted")
			}
			if mode == "canceled" {
				r.Cancel()
			}
			retry, err := r.Finish()
			if (mode == "fail") != retry || (mode == "fail") != (err != nil) {
				t.Fatalf("recovery %t err %v", retry, err)
			}
			if _, statErr := os.Stat(path + stageSuffix); !os.IsNotExist(statErr) {
				t.Errorf("stale stage %v", statErr)
			}
			if retry || mode == "canceled" {
				assertPrevious(t, path)
			} else if st, e := os.Stat(path); e != nil || st.Size() <= 3 {
				t.Fatal("ready image not published")
			}
		})
	}
}

func installedImageInfo(t *testing.T, path string) os.FileInfo {
	t.Helper()
	// os.Stat on Windows looks up the file ID lazily by pathname.
	// Capture it from a handle while the original is still installed.
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	original, err := f.Stat()
	if closeErr := f.Close(); err != nil || closeErr != nil {
		t.Fatalf("inspect original: %v / %v", err, closeErr)
	}
	return original
}

func TestComponentTrayStartup(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		running bool
	}{
		{"fail", false}, {"fail", true}, {"ready", true}, {"stop-error", true}, {"lost-ack", true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			path := installFixture(t, tc.mode)
			marker := path + ".relaunched"
			t.Setenv("SAVECRAFT_TEST_RELAUNCH", marker)
			relaunch := (tc.mode == "fail" || tc.mode == "lost-ack") && tc.running
			if relaunch {
				// Give the working image a distinct identity. The ordinary launch
				// writes a marker; a replacement launch only speaks the pipe protocol.
				staged, err := stageCopy(path+stageSuffix, path+".previous")
				if err != nil {
					t.Fatal(err)
				}
				if err = publish(staged, path); err != nil {
					t.Fatal(err)
				}
			}
			original := installedImageInfo(t, path)
			stopped := false
			stop := func(name string, pid int) (string, error) {
				stopped = true
				if name != path || pid <= 0 {
					t.Error("incorrect process selection")
				}
				if tc.mode == "stop-error" {
					return "", errors.New("cannot stop")
				}
				if tc.running {
					return path, nil
				}
				return "", nil
			}
			h := trayHandoff{stop, restoreTray, func(ctx context.Context, image string) error {
				if !relaunch {
					t.Errorf("unexpected launch of %q", image)
					return nil
				}
				return relaunchTray(ctx, image)
			}}
			err := h.restart(t.Context(), path)
			if !stopped || (err == nil) != (tc.mode == "ready") {
				t.Fatalf("startup: %v", err)
			}
			current, statErr := os.Stat(path)
			if statErr != nil || os.SameFile(original, current) != (err != nil) {
				t.Fatal("unexpected startup image after activation")
			}
			if relaunch {
				deadline := time.Now().Add(5 * time.Second)
				for {
					if b, readErr := os.ReadFile(marker); readErr == nil && string(b) == "restarted" {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("working tray not relaunched")
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
		})
	}
	path := filepath.Join(t.TempDir(), "fresh.exe")
	if err := os.WriteFile(path+stageSuffix, []byte("bad"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := (trayHandoff{}).restart(t.Context(), path); err == nil {
		t.Error("launched bad image")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("missing tray will not retry")
	}
}

// Exercise atomic publication over a real mapped image, including on Windows.
func TestComponentRunningImage(t *testing.T) {
	target := installFixture(t, "ready")
	if err := publish(target+stageSuffix, target); err != nil {
		t.Fatal(err)
	}
	child, err := handoff.Start(exec.Command(target))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if child != nil {
			child.Abort()
		}
	}()
	// Exercise the same retention and publication as a live daemon.
	// The predecessor stays mapped until the new child has acknowledged.
	if _, err = stageCopy(target, target); err != nil {
		t.Fatal(err)
	}
	candidate := installedImageInfo(t, target+stageSuffix)
	next, err := handoff.Start(exec.Command(target + stageSuffix))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commitImage(next, target, "", publish); err != nil {
		t.Fatal(err)
	}
	// Model the old daemon returning from Finish after acknowledgment.
	child.Abort()
	child = nil
	if err = next.Wait(); err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(candidate, installedImageInfo(t, target)) {
		t.Fatal("ready image did not replace running predecessor")
	}
	assertHandoffClean(t, target)
}

// Pass the same service lifetime through two handoffs. The last child
// waits for proof the middle generation returned from Finish, then exits.
// A parent-per-update wait would deadlock until the fixture deadline.
func runGeneration(mode string, inherited *os.File) int {
	if inherited == nil {
		return 3
	}
	defer inherited.Close()
	path := os.Getenv("SAVECRAFT_TEST_PATH")
	if mode == "middle" {
		if os.Setenv("SAVECRAFT_TEST_REPLACEMENT", "last") != nil {
			return 4
		}
		r := Restart{Inherited: inherited}
		if err := r.Prepare(path, false); err != nil {
			return 5
		}
		if retry, err := r.Finish(); err != nil || retry {
			return 6
		}
		if os.WriteFile(path+".returned", nil, 0o600) != nil {
			return 7
		}
		return 0
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path + ".returned"); err == nil {
			// Exceed the pipe buffer so completion requires the service PID to
			// drain it after reaping the middle generation. An early close fails
			// the write even if this child runs first.
			if _, err := inherited.Write(make([]byte, 2<<20)); err != nil {
				return 10
			}
			if os.WriteFile(path+".done", nil, 0o600) != nil {
				return 8
			}
			return 0
		}
		time.Sleep(10 * time.Millisecond)
	}
	return 9
}

func TestComponentServiceLifetime(t *testing.T) {
	if runtime.GOOS == windowsOS {
		t.Skip("service PID tracking on Unix only")
	}
	path := installFixture(t, "middle")
	t.Setenv("SAVECRAFT_TEST_PATH", path)
	var root Restart
	if err := root.Prepare(path, true); err != nil {
		t.Fatal(err)
	}
	if retry, err := root.Finish(); err != nil || retry {
		t.Fatalf("service failed: %v %t", err, retry)
	}
	if _, err := os.Stat(path + ".done"); err != nil {
		t.Fatal("service PID failed to cover the final generation or middle did not return")
	}
}

// Use the actual replacement protocol and a locally signed fixture image.
func replacementRelease(t *testing.T, mode string) *HTTPUpdater {
	t.Helper()
	t.Setenv("SAVECRAFT_TEST_REPLACEMENT", mode)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	return signedRelease(t, "3", "", data)
}

func TestComponentTrayRollbackRepair(t *testing.T) {
	u := replacementRelease(t, "lost-ack")
	for _, state := range []string{"missing", "stale", "interrupted"} {
		t.Run(state, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "tray.exe")
			if state != "missing" {
				seedPrevious(t, path)
			}
			u.SetTrayTarget(path, func(ctx context.Context, target string) error {
				h := trayHandoff{stop: func(string, int) (string, error) { return "", nil }, restore: restoreTray}
				err := h.restart(ctx, target)
				if state == "interrupted" && errors.Is(err, errRolledBack) {
					panic(err) // Simulate interruption before installTray can update the journal.
				}
				return err
			})
			pair, err := u.Check(t.Context(), "2", windowsPlatform)
			if err != nil {
				t.Fatal(err)
			}
			func() {
				defer func() {
					if v := recover(); v != nil {
						var ok bool
						if err, ok = v.(error); !ok || state != "interrupted" {
							panic(v)
						}
					}
				}()
				err = u.Apply(t.Context(), pair.Tray, path)
			}()
			if !errors.Is(err, errRolledBack) || !errors.Is(err, io.EOF) {
				t.Fatalf("expected lost acknowledgment after publication, got %v", err)
			}
			if state != "missing" {
				assertPrevious(t, path)
			} else if _, err = os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("published image survived rollback: %v", err)
			}

			assertTargetUnlocked(t, path)

			// The failed release is withdrawn. A fresh updater must still repair v2.
			retry := trayRelease(t, "2", "")
			retry.cacheDir = u.cacheDir
			retry.SetTrayTarget(path, nil)
			repair, err := retry.Check(t.Context(), "2", windowsPlatform)
			if err != nil || repair.Tray == nil {
				t.Fatalf("rollback blocked repair: %+v %v", repair, err)
			}
			err = retry.Apply(t.Context(), repair.Tray, path)
			if err != nil || !matchesDigest(t.Context(), path, repair.Tray.SHA256) {
				t.Fatalf("failed to repair tray: %v", err)
			}
		})
	}
}

func TestComponentStopDuringStandby(t *testing.T) {
	for _, component := range []string{"daemon", "tray"} {
		t.Run(component, func(t *testing.T) { testStopDuringStandby(t, component) })
	}
}

func testStopDuringStandby(t *testing.T, component string) {
	t.Helper()
	var path string
	if component == "tray" {
		path = filepath.Join(t.TempDir(), "tray.exe")
		seedPrevious(t, path)
	} else {
		path = installFixture(t, "stall")
	}
	marker := path + ".started"
	t.Setenv("SAVECRAFT_TEST_PATH", marker)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var r Restart
	done := make(chan error, 1)
	if component == "tray" {
		u := replacementRelease(t, "stall")
		u.SetTrayTarget(path, func(ctx context.Context, target string) error {
			h := trayHandoff{stop: func(string, int) (string, error) {
				t.Error("stopped previous tray during shutdown")
				return "", errors.New("unexpected stop")
			}}
			return h.restart(ctx, target)
		})
		pair, err := u.Check(ctx, "2", windowsPlatform)
		if err != nil {
			t.Fatal(err)
		}
		go func() { done <- u.Apply(ctx, pair.Tray, path) }()
	} else {
		go func() { done <- r.PrepareContext(ctx, path, true) }()
	}
	// Allow for staging and verifying the signed test executable under -race.
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("no standby fixture: %v", err)
		case <-deadline.C:
			t.Fatal("fixture never started")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			r.Cancel()
			t.Fatalf("standby ignored explicit stop: %v", err)
		}
	case <-time.After(2 * time.Second):
		<-done
		r.Cancel()
		t.Fatal("shutdown waited for stalled standby")
	}
	if retry, err := r.Finish(); retry || err != nil {
		t.Fatalf("restart after shutdown: %t %v", retry, err)
	}
	assertPrevious(t, path)
	if _, err := os.Stat(path + stageSuffix); !os.IsNotExist(err) {
		t.Fatalf("stage after shutdown: %v", err)
	}
	assertTargetUnlocked(t, path)
}
