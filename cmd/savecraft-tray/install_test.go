package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
)

func TestInstallFailuresAreDistinct(t *testing.T) {
	synctest.Test(t, testInstallFailures)
}

func testInstallFailures(t *testing.T) {
	for _, tc := range []struct{ failure, operations, detail string }{
		{"/create", "/create /create", "creation failed"},
		{"/run", "/create /run launch /run launch /delete", "run failed"},
		{"launch", "/create /run launch /run launch /delete", "did not launch"},
		{"setup", "/create /run launch setup /delete", "setup failed"},
		{"health", "/create /run launch setup health /delete", "did not become ready"},
		{"/delete", "/create /run launch setup health /delete /delete", "Task cleanup failed"},
		{"", "/create /run launch setup health /delete", "Daemon and tray ready"},
	} {
		var log bytes.Buffer
		var steps []string
		step := func(args ...string) error {
			steps = append(steps, args[0])
			if args[0] == tc.failure || (args[0] == "launch" && tc.failure == "/run") {
				return errors.New(`unavailable: C:\Users\CANARY\tray.exe`)
			}
			return nil
		}
		err := launchTask(
			&log,
			"task",
			step,
			func() error { return step("launch") },
			func() error { return step("setup") },
			func() bool { return step("health") == nil },
		)
		wantSuccess := tc.failure == "" || tc.failure == "/delete"
		if (err == nil) != wantSuccess || strings.Join(steps, " ") != tc.operations {
			t.Errorf("%+v steps=%v err=%v", tc, steps, err)
		}
		if strings.Contains(log.String(), "CANARY") {
			t.Errorf("%s leaked the profile path into startup.log", tc.failure)
		}
		detail := log.String()
		if err != nil {
			detail = startupMessage(err)
		}
		if strings.Contains(detail, "CANARY") || !strings.Contains(detail, tc.detail) {
			t.Errorf("expected %q in %q", tc.detail, detail)
		}
	}
}

func TestStartupMessageOmitsWrapper(t *testing.T) {
	err := fmt.Errorf("CANARY: %w", startupError("setup failed"))
	if got := startupMessage(err); got != "setup failed" {
		t.Fatalf("unexpected startup message %q", got)
	}
}

func TestStableReadinessRequiresInstalledVersionAndTray(t *testing.T) {
	var s startupSamples
	for i, sample := range []struct {
		version string
		tray    bool
	}{
		{"new", true}, {"new", true}, {"old", true}, {"new", true}, {"new", false}, {"new", true}, {"new", true}, {"new", true},
	} {
		if s.observe(bootStatus{State: "running", Version: sample.version}, "new", sample.tray) != (i == 7) {
			t.Fatalf("incorrect readiness at %d", i)
		}
	}
}

func TestLaunchRetriesTransientSchedulerFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, failure := range []string{"/create", "/run", "launch", "/delete"} {
			var log bytes.Buffer
			count := make(map[string]int)
			step := func(args ...string) error {
				count[args[0]]++
				if failure == "/run" && args[0] == "launch" && count["/run"] == 1 {
					return errors.New("no launch signal")
				}
				if args[0] == failure && count[failure] == 1 {
					return errors.New("CANARY")
				}
				return nil
			}
			err := launchTask(&log, "task", step,
				func() error { return step("launch") },
				func() error { return step("setup") },
				func() bool { return step("health") == nil })
			if err != nil || count[failure] != 2 || count["setup"] != 1 || count["health"] != 1 ||
				strings.Contains(log.String(), "CANARY") || !strings.Contains(log.String(), "Daemon and tray ready") {
				t.Fatalf("steps=%v err=%v log=%q", count, err, log.String())
			}
		}
	})
}

func TestCreateTimeoutCleansUpPossibleOrphan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var steps []string
		run := func(args ...string) error {
			steps = append(steps, args[0])
			if args[1] != "/tn" || args[2] != "task" {
				t.Fatalf("unexpected target: %v", args)
			}
			if len(steps) == 1 {
				return context.DeadlineExceeded
			}
			if args[0] == "/create" {
				return errors.New("already exists")
			}
			return nil
		}
		err := launchTask(&bytes.Buffer{}, "task", run, nil, nil, nil)
		if err == nil || strings.Join(steps, " ") != "/create /create /delete" {
			t.Fatalf("steps=%v err=%v", steps, err)
		}
	})
}

func TestInstallPreservesExistingStartupLog(t *testing.T) {
	for _, linked := range []bool{false, true} {
		dir := t.TempDir()
		path := filepath.Join(dir, "startup.log")
		if linked {
			other := filepath.Join(dir, "unrelated")
			if err := os.WriteFile(other, []byte("sentinel"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(other, path); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(path, []byte("sentinel"), 0o600); err != nil {
			t.Fatal(err)
		}
		log, err := createStartupLog(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := log.WriteString("new attempt"); err != nil {
			t.Fatal(err)
		}
		if err := log.Close(); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(filepath.Base(log.Name()), "startup-") {
			t.Fatalf("missing fallback log: %s", log.Name())
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "sentinel" {
			t.Fatalf("linked=%v: startup.log changed: %q, %v", linked, data, err)
		}
	}
}
