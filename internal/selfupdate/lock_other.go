//go:build !windows

package selfupdate

import (
	"fmt"
	"math"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
)

// Separate services can share an installation. Keep a stable lock inode
// beside the target, independent of the cache and the images being renamed.
// Close releases it even on process exit. Never unlink a contender's lock.
func lockTarget(path string) (func(), error) {
	// #nosec G703 -- local executable path with a fixed suffix, never from the manifest. Refuse symlinks.
	file, err := os.OpenFile(filepath.Clean(path+".update.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("%w: open component lock: %w", daemon.ErrUpdateStorage, err)
	}
	fd := file.Fd()
	if fd > math.MaxInt {
		_ = file.Close()
		return nil, fmt.Errorf("lock component for update: %w", unix.EBADF)
	}
	if err = unix.Flock(int(fd), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("lock component for update: %w", err)
	}
	return func() { _ = file.Close() }, nil
}
