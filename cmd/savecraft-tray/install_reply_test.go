package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"testing/synctest"
)

func TestLaunchTaskLostRunReplies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, delayed := range []bool{false, true} {
			var log bytes.Buffer
			var launches, setups, checks, cleanups int
			run := func(args ...string) error {
				switch args[0] {
				case "/run":
					launches++
					return context.DeadlineExceeded
				case "/delete":
					cleanups++
				}
				return nil
			}
			waitLaunch := func() error {
				if delayed && launches == 1 {
					return context.DeadlineExceeded
				}
				return nil
			}
			waitSetup := func() error { setups++; return nil }
			healthy := func() bool { checks++; return true }
			err := launchTask(&log, "fixture", run, waitLaunch, waitSetup, healthy)
			if err != nil || (delayed && launches != 2) || setups != 1 || checks != 1 || cleanups != 1 ||
				!strings.Contains(log.String(), "Daemon and tray ready") {
				t.Fatalf("error %v, launches %d, setups %d, checks %d, cleanups %d, log %q",
					err, launches, setups, checks, cleanups, log.String())
			}
		}
	})
}
