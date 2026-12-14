//go:build windows

package svcmgr

import (
	"errors"
	"fmt"
	"os"
	"testing"
)

func TestDaemonInstanceLifecycle(t *testing.T) {
	app := fmt.Sprintf("instance-test-%d", os.Getpid())
	checkRunning := func(want bool) {
		t.Helper()
		if got, err := DaemonRunning(app); err != nil || got != want {
			t.Fatalf("DaemonRunning = %v, %v, want %v", got, err, want)
		}
	}

	checkRunning(false)
	stopped := errors.New("daemon stopped")
	err := WithDaemonInstance(app, func() error {
		checkRunning(true)
		for range 38 {
			if err := WithDaemonInstance(app, func() error {
				t.Fatal("duplicate entered daemon startup")
				return nil
			}); err != nil {
				t.Fatalf("duplicate launch: %v", err)
			}
		}
		checkRunning(true)
		return WithDaemonInstance(app+"-staging", func() error { return stopped })
	})
	if !errors.Is(err, stopped) {
		t.Fatalf("independent launch returned %v, want daemon error", err)
	}

	// Any leaked handle from a duplicate or a tray probe blocks the update.
	checkRunning(false)
	if err := WithDaemonInstance(app, func() error { return stopped }); !errors.Is(err, stopped) {
		t.Fatalf("replacement launch returned %v, want daemon error", err)
	}
}

func TestDaemonInstanceFailsClosed(t *testing.T) {
	err := WithDaemonInstance("invalid\x00name", func() error {
		t.Fatal("started without a mutex")
		return nil
	})
	if err == nil {
		t.Fatal("expected mutex name error")
	}
}
