package selfupdate

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/joshsymonds/savecraft-client/internal/selfupdate/updatefile"
)

// Reuse target-specific names after interruption,
// without scanning the user's bin directory or following preexisting links.
const (
	stageSuffix    = updatefile.StageSuffix
	rollbackBase   = updatefile.RollbackBase
	rollbackSuffix = updatefile.RollbackSuffix
)

// StartupPath maps the staged executable back to its stable service path.
func StartupPath(executable string) string {
	return strings.TrimSuffix(executable, stageSuffix)
}

func clearStage(path string) error {
	if st, err := os.Lstat(path); err == nil {
		if !st.Mode().IsRegular() {
			return fmt.Errorf("unexpected staging file type: %s", path)
		}
		if err = os.Remove(path); err != nil {
			return fmt.Errorf("clear previous attempt: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("check staging path: %w", err)
	}
	return nil
}

func freshFile(path string) (*os.File, error) {
	if err := clearStage(path); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Clean(path), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create stage: %w", err)
	}
	return f, nil
}

// A crash between savePrevious and publish leaves a second name for the
// live image. Windows setup requires a single link. Under exclusive ownership
// reclaim only that alias, never a distinct predecessor needed for recovery.
func clearRollbackLink(path string) bool {
	backup := path + rollbackSuffix
	link, err := os.Lstat(backup)
	if err != nil || !link.Mode().IsRegular() {
		return false
	}
	live, err := os.Lstat(path)
	if err != nil || !live.Mode().IsRegular() || !os.SameFile(live, link) {
		return false
	}
	return removeRollback(backup) == nil
}

// Link without moving the live target. Fall back to a synced copy on
// filesystems without hard links. A missing tray has no prior image.
func savePrevious(path string) (string, error) {
	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect prior image: %w", err)
	}
	if !st.Mode().IsRegular() {
		return "", errors.New("unexpected startup image type")
	}
	backup := path + rollbackSuffix
	if clearErr := removeRollback(backup); clearErr != nil {
		return "", clearErr
	}
	if err = os.Link(path, backup); err == nil {
		return backup, nil
	}
	return stageCopy(path, path+rollbackBase)
}

// The cache may be on a different volume. Keep the launchable candidate
// beside the startup path so publication is a single rename after readiness.
func stageCopy(srcPath, target string) (string, error) {
	src, err := os.Open(filepath.Clean(srcPath))
	if err != nil {
		return "", fmt.Errorf("open component: %w", err)
	}
	defer src.Close()
	return stageBinary(src, target)
}

func stageBinary(src io.Reader, target string) (string, error) {
	dst, err := freshFile(target + stageSuffix)
	if err != nil {
		return "", err
	}
	if _, err = io.Copy(dst, src); err == nil {
		const executableMode = 0o700
		err = dst.Chmod(executableMode)
	}
	if err == nil {
		err = dst.Sync()
	}
	if err = errors.Join(err, dst.Close()); err != nil {
		cleanupTempFiles(dst.Name())
		return "", fmt.Errorf("stage binary: %w", err)
	}
	return dst.Name(), nil
}

func replaceBinary(src, target string) error {
	staged, err := stageCopy(src, target)
	if err != nil {
		return err
	}
	defer cleanupTempFiles(staged, src)
	return publish(staged, target)
}
