package svcmgr

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func lockInstance(dir *os.File, app string, mode int) error {
	if app != stagingApp {
		// Keep the original production lock across mixed-version handoffs.
		if err := unix.Flock(unixFD(dir), mode|unix.LOCK_NB); err != nil {
			return fmt.Errorf("lock profile: %w", err)
		}
		return nil
	}

	// Linux open-file-description locks are independent of flock and live
	// until this handle closes. HOME is read-only under systemd. Announce
	// a shared lock on byte 0 (daemon) or 1 (removal), then check for a
	// conflicting handle. GETLK ignores this handle's own announcement.
	// Two racing callers can both fail, but cannot both pass a conflict.
	claim := unix.Flock_t{Type: unix.F_RDLCK, Len: 1}
	probe := unix.Flock_t{Type: unix.F_WRLCK, Start: 1, Len: 1}
	if mode == unix.LOCK_EX {
		claim.Start = 1
		probe.Start, probe.Len = 0, 2
	}
	if err := unix.FcntlFlock(dir.Fd(), unix.F_OFD_SETLK, &claim); err != nil {
		return fmt.Errorf("lock staging profile: %w", err)
	}
	if err := unix.FcntlFlock(dir.Fd(), unix.F_OFD_GETLK, &probe); err != nil {
		return fmt.Errorf("verify staging profile lock: %w", err)
	}
	if probe.Type != unix.F_UNLCK {
		return unix.EWOULDBLOCK
	}
	return nil
}
