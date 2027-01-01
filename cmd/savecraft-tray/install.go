package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// The MSI runs before the diagnostic logger exists. Only fixed startup
// failures may reach startup.log or the installer dialog.
type startupError string

func (e startupError) Error() string { return string(e) }

func startupMessage(err error) string {
	if failure, ok := errors.AsType[startupError](err); ok {
		return string(failure)
	}
	return "Savecraft startup failed"
}

// launchTask distinguishes scheduler acceptance from execution and readiness.
// A timeout may leave a registered task even when schtasks returned no result.
func launchTask(
	log io.Writer,
	task string,
	run func(...string) error,
	waitLaunch, waitSetup func() error,
	healthy func() bool,
) error {
	// Reuse the task and its single setup permit across both launch requests.
	// A lost scheduler reply does not mean the first request wasn't delivered.
	retry := func(action func() error) error {
		if err := action(); err != nil {
			fmt.Fprintln(log, "Retrying scheduler step")
			time.Sleep(time.Second)
			return action()
		}
		return nil
	}
	var cleanup bool
	defer func() {
		if !cleanup {
			return
		}
		remove := func() error { return run("/delete", "/tn", task, "/f") }
		if err := retry(remove); err != nil {
			fmt.Fprintln(log, "Task cleanup failed. Check Task Scheduler for a leftover Savecraft launch task.")
		}
	}()
	create := func() error {
		err := run("/create", "/tn", task)
		if err == nil || errors.Is(err, context.DeadlineExceeded) {
			cleanup = true
		}
		return err
	}
	if err := retry(create); err != nil {
		return startupError("scheduled task creation failed")
	}
	fmt.Fprintln(log, "Task created")
	launch := func() error {
		runErr := run("/run", "/tn", task)
		if runErr == nil {
			fmt.Fprintln(log, "Launch requested")
		}
		// Bootstrap can signal launch even when the scheduler reply is lost.
		if err := waitLaunch(); err != nil {
			if runErr != nil {
				return startupError("scheduled task run failed")
			}
			return startupError("setup did not launch")
		}
		return nil
	}
	if err := retry(launch); err != nil {
		return err
	}
	fmt.Fprintln(log, "Setup launched")
	// An existing same-version daemon can still be healthy after setup
	// failed to replace rejected credentials. Require this attempt's result.
	if err := waitSetup(); err != nil {
		return startupError("setup failed")
	}
	if !healthy() {
		return startupError("setup launched but installed daemon version or tray did not become ready")
	}
	fmt.Fprintln(log, "Daemon and tray ready")
	return nil
}

type startupSamples struct{ consecutive int }

func (s *startupSamples) observe(b bootStatus, version string, tray bool) bool {
	if b.ready() && b.Version == version && tray {
		s.consecutive++
	} else {
		s.consecutive = 0
	}
	return s.consecutive >= 3
}

// Never truncate or append to a pre-existing file, including a link.
// Keep the conventional startup.log for a fresh installation.
func createStartupLog(dir string) (*os.File, error) {
	log, err := os.OpenFile(filepath.Join(dir, "startup.log"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		log, err = os.CreateTemp(dir, "startup-*.log")
	}
	if err != nil {
		return nil, startupError("Could not create startup log")
	}
	return log, nil
}
