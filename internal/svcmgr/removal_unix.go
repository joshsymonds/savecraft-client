//go:build !windows

package svcmgr

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"

	"golang.org/x/sys/unix"
)

// unixFD preserves the invalid descriptor sentinel from File.Fd on closed files.
func unixFD(file *os.File) int {
	fd := file.Fd()
	if fd > math.MaxInt {
		return -1
	}
	return int(fd)
}

func (f removalFile) linkedConfig() (bool, error) {
	return multipleLinks(f.info), nil
}

func multipleLinks(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return !ok || stat.Nlink != 1
}

func sharedEnv(name string, info os.FileInfo) bool {
	return name == "env" && info.Mode().IsRegular() && multipleLinks(info)
}

func redirected(info os.FileInfo) bool { return info.Mode()&os.ModeSymlink != 0 }

// Older releases have no profile lock. A user can run either published
// architecture directly, without renaming it to the installed service name.
func daemonImages(cfg Config) []string {
	release := cfg.Name + "-" + runtime.GOOS + "-"
	return []string{cfg.Name, "savecraftd", release + "amd64", release + "arm64"}
}

func daemonImage(name string, cfg Config) bool {
	return slices.Contains(daemonImages(cfg), name)
}

func uninstallPlatform(
	cfg Config,
	paths UninstallPaths,
	_ io.Writer,
	system removalSystem,
	finish finishRemoval,
) error {
	plan, err := planRemoval(paths)
	if err != nil {
		return err
	}
	return removeService(cfg, system, plan, func() error {
		return finish(plan, func() error { return confirmProcessesStopped(cfg, system) })
	})
}

// Unix unlink has no compare-and-remove option. Claim the name in a new
// private directory first. A restore racing the rename is either left at
// its original path or moved back without overwriting a newer restore.
func (f removalFile) removeVerified(dir *os.Root, name string) error {
	return f.removeStaged(dir, name, nil)
}

// Run beforeUnlink while the verified file is off its original path.
// A failed operation uses the same exclusive restore as a failed unlink.
func (f removalFile) removeStaged(dir *os.Root, name string, beforeUnlink func() error) error {
	if f.info.IsDir() {
		empty, err := isEmpty(dir, name)
		if err != nil || !empty {
			return err
		}
	}
	parent, err := dir.Open(".")
	if err != nil {
		return fmt.Errorf("open removal parent: %w", err)
	}
	defer parent.Close()
	stage := ".savecraft-remove-" + rand.Text()
	const privateMode = 0o700
	if mkErr := dir.Mkdir(stage, privateMode); mkErr != nil {
		return fmt.Errorf("create private removal directory: %w", mkErr)
	}
	from := unixFD(parent)
	claimErr := f.removeClaimed(dir, name, stage, from, beforeUnlink)
	if cleanupErr := unix.Unlinkat(from, stage, unix.AT_REMOVEDIR); cleanupErr != nil {
		return errors.Join(claimErr, fmt.Errorf("remove private directory: %w", cleanupErr))
	}
	return claimErr
}

// Never move a populated directory to prune it.
func isEmpty(dir *os.Root, name string) (bool, error) {
	child, err := openTarget(dir, name)
	if err != nil {
		return false, err
	}
	defer child.Close()
	_, err = child.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect directory: %w", err)
	}
	return false, nil
}

func (f removalFile) removeClaimed(dir *os.Root, name, stage string, from int, beforeUnlink func() error) error {
	private, err := dir.OpenRoot(stage)
	if err != nil {
		return fmt.Errorf("open private directory: %w", err)
	}
	defer closeDirectory(private)
	handle, err := private.Open(".")
	if err != nil {
		return fmt.Errorf("open private handle: %w", err)
	}
	defer handle.Close()
	to := unixFD(handle)
	if moveErr := renameExclusive(from, name, to, name); moveErr != nil {
		return fmt.Errorf("claim removal target: %w", moveErr)
	}
	info, err := private.Lstat(name)
	if err == nil && (!f.matches(info) || sharedEnv(name, info)) {
		err = errTargetChanged
	}
	if err == nil && beforeUnlink != nil {
		err = beforeUnlink()
	}
	if err == nil {
		flags := 0
		if f.info.IsDir() {
			flags = unix.AT_REMOVEDIR
		}
		err = unix.Unlinkat(to, name, flags)
	}
	if err == nil {
		return nil
	}
	if restoreErr := renameExclusive(to, name, from, name); restoreErr != nil {
		return fmt.Errorf(
			"recover preserved target at %s: %w",
			filepath.Join(dir.Name(), stage, name),
			errors.Join(err, restoreErr),
		)
	}
	if f.info.IsDir() && errors.Is(err, unix.ENOTEMPTY) {
		return nil
	}
	return fmt.Errorf("preserved removal target: %w", err)
}
