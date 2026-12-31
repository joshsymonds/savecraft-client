//go:build !windows

package envfile

import (
	"fmt"
	"math"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func sharedFile(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return !ok || stat.Nlink != 1
}

// Lock the directory because the env inode changes on every write.
// The Linux installer takes this same lock during profile migration.
func lockDirectory(dir string) (*os.File, error) {
	directory, err := os.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open profile directory: %w", err)
	}
	fd := directory.Fd()
	if fd > math.MaxInt {
		_ = directory.Close()
		return nil, fmt.Errorf("lock profile directory: %w", unix.EBADF)
	}
	if err = unix.Flock(int(fd), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = directory.Close()
		return nil, fmt.Errorf("lock profile directory: %w", err)
	}
	return directory, nil
}
