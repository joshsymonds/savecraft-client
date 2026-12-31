//go:build !windows

package svcmgr

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// WithDaemonInstance shares a lock with other launches. Only removal needs
// exclusive access. The home directory survives config pruning and upgrades.
func WithDaemonInstance(app string, run func() error) error {
	return withProfileLock(app, unix.LOCK_SH, run)
}

func withProfileLock(app string, mode int, run func() error) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("locate profile: %w", err)
	}
	//nolint:gosec // Read-only handle to the user home directory for flock.
	dir, err := os.Open(home)
	if err != nil {
		return fmt.Errorf("open profile: %w", err)
	}
	defer dir.Close()
	if lockErr := lockInstance(dir, app, mode); lockErr != nil {
		return fmt.Errorf("cannot confirm exclusive removal or daemon access to profile: %w", lockErr)
	}
	return run()
}
