package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sync"

	"github.com/joshsymonds/savecraft-client/internal/selfupdate/handoff"
	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

func startInstance(appName string, run func() error) error {
	if err := svcmgr.WithDaemonInstance(appName, run); err != nil {
		return fmt.Errorf("run daemon instance: %w", err)
	}
	return nil
}

// Restart owns one standby child across graceful daemon shutdown.
type Restart struct {
	mu        sync.Mutex
	child     *handoff.Child
	unlock    func()
	path      string
	updated   bool
	lifetime  *os.File
	Inherited *os.File
	// The successor rechecks the signed manifest before retrying this tray.
	RetryTray string
}

const windowsOS = "windows"
const retryTrayEnv = "SAVECRAFT_RETRY_TRAY"

// TakeTrayRetry consumes the failed tray version passed to the successor.
func TakeTrayRetry() string {
	v := os.Getenv(retryTrayEnv)
	_ = os.Unsetenv(retryTrayEnv)
	return v
}

func (r *Restart) reserveStage(path string, unlock func()) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.child != nil || r.unlock != nil {
		return errors.New("daemon stage already reserved")
	}
	r.path, r.unlock = path, unlock
	return nil
}

func (r *Restart) releaseStage() {
	if r.unlock != nil {
		r.unlock()
		r.unlock = nil
	}
}

// Prepare never changes the startup path. A launch failure or crash leaves
// the working image in place, even with no tray or service supervisor.
func (r *Restart) Prepare(path string, updated bool) error {
	return r.PrepareContext(context.Background(), path, updated)
}

// PrepareContext stops waiting for standby on an explicit service shutdown.
func (r *Restart) PrepareContext(ctx context.Context, path string, updated bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.child != nil {
		return errors.New("restart already pending")
	}
	if err := r.prepare(ctx, path, updated); err != nil {
		r.releaseStage()
		return err
	}
	return nil
}

func (r *Restart) prepare(ctx context.Context, path string, updated bool) error {
	if r.unlock != nil && (!updated || path != r.path) {
		return errors.New("restart differs from reserved daemon stage")
	}
	executable := path
	if updated {
		if r.unlock == nil {
			unlock, err := lockTarget(path)
			if err != nil {
				return err
			}
			r.unlock = unlock
		}
		executable += stageSuffix
	}
	// #nosec G204 G702 -- the running executable or its verified sibling, both selected locally.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), executable, "run")
	cmd.Env = append(cmd.Environ(), retryTrayEnv+"="+r.RetryTray)
	if runtime.GOOS != windowsOS {
		cmd.Stderr = os.Stderr
		if err := r.passLifetime(cmd); err != nil {
			return err
		}
		if r.lifetime != nil {
			defer cmd.ExtraFiles[0].Close()
		}
	}
	child, err := handoff.StartContext(ctx, cmd)
	if err != nil {
		if updated {
			cleanupTempFiles(executable)
		}
		if r.lifetime != nil {
			_ = r.lifetime.Close()
		}
		return fmt.Errorf("prepare daemon child: %w", err)
	}
	r.child, r.path, r.updated = child, path, updated
	return nil
}

// ConfirmDaemon acknowledges publication before cleaning up the previous
// Windows image. Only the acknowledged successor can outlive the mapping.
func ConfirmDaemon() error {
	after := capturePredecessor()
	if err := handoff.Ready(); err != nil {
		return fmt.Errorf("accept daemon replacement: %w", err)
	}
	if after != nil {
		after()
	}
	return nil
}

// Cancel discards a prepared child if an explicit stop won the race
// with a restart request. Called after the daemon joins its update worker.
func (r *Restart) Cancel() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.child != nil {
		r.child.Abort()
		r.child = nil
		if r.lifetime != nil {
			_ = r.lifetime.Close()
		}
		if r.updated {
			cleanupTempFiles(r.path + stageSuffix)
		}
	}
	r.releaseStage()
}

// Finish completes startup and reports whether the parent must resume service.
func (r *Restart) Finish() (recoverDaemon bool, err error) {
	r.mu.Lock()
	child := r.child
	if child == nil {
		r.releaseStage()
		r.mu.Unlock()
		return false, nil
	}
	r.mu.Unlock()
	if r.lifetime != nil {
		defer r.lifetime.Close()
	}
	if r.updated {
		err = commitImage(child, r.path, publish)
	} else {
		err = child.Activate()
	}
	if err != nil && r.updated {
		cleanupTempFiles(r.path + stageSuffix)
	}
	// The service PID can wait for generations. Let the successor update
	// immediately once the handoff or rollback has finished.
	r.mu.Lock()
	r.releaseStage()
	r.mu.Unlock()
	if err != nil {
		return true, fmt.Errorf("replacement startup: %w", err)
	}
	if r.lifetime == nil {
		return false, detach(child)
	}
	// Only the original service PID waits. Intermediate generations exit
	// after passing the write end to their confirmed successor.
	waitErr := child.Wait()
	_, pipeErr := io.Copy(io.Discard, r.lifetime)
	if err = errors.Join(waitErr, pipeErr); err != nil {
		return false, fmt.Errorf("replacement exit: %w", err)
	}
	return false, nil
}

// Only a completed restore authorizes undoing a pending tray release.
// A failed restore or a detach error leaves publication uncertain.
var errRolledBack = errors.New("replacement rolled back")

// Keep the live name intact until the atomic rename and retain its prior
// image until the child acknowledges release. Commit reaps a failed child
// before returning, so recovery never races its use of the replacement.
func commitImage(child *handoff.Child, path string, restore func(string, string) error) error {
	var previous string
	var published bool
	err := child.Commit(func() error {
		var err error
		previous, err = savePrevious(path)
		if err != nil {
			return err
		}
		err = publish(path+stageSuffix, path)
		published = err == nil
		return err
	})
	if err != nil && published {
		var restoreErr error
		if previous == "" {
			// Returning a first install to its staging slot also leaves durable
			// evidence of rollback if the journal cannot be rewritten.
			restoreErr = publish(path, path+stageSuffix)
		} else {
			restoreErr = restore(previous, path)
		}
		if restoreErr != nil {
			return errors.Join(err, fmt.Errorf("restore prior image: %w", restoreErr))
		}
		return errors.Join(err, errRolledBack)
	}
	if previous != "" {
		if cleanupErr := removeRollback(previous); cleanupErr != nil {
			fmt.Fprintf(os.Stderr, "clean up rollback image: %v\n", cleanupErr)
		}
	}
	if err != nil {
		return fmt.Errorf("commit replacement: %w", err)
	}
	return nil
}

func detach(child *handoff.Child) error {
	if err := child.Release(); err != nil {
		return fmt.Errorf("detach replacement: %w", err)
	}
	return nil
}

func restartTray(ctx context.Context, path string, stop func(string, int) (bool, error)) error {
	staged := path + stageSuffix
	// #nosec G204 -- the verified stage beside the locally configured tray.
	child, err := handoff.StartContext(ctx, exec.CommandContext(context.WithoutCancel(ctx), staged))
	if err != nil {
		return fmt.Errorf("launch new tray: %w", err)
	}
	running, err := stop(path, child.PID())
	if err != nil {
		child.Abort()
	} else {
		// Once the old tray has stopped, complete publication or restore it.
		err = commitImage(child, path, restoreTray) //nolint:contextcheck // Commit must survive parent shutdown.
	}
	if err == nil {
		return detach(child)
	}
	if running {
		old := exec.CommandContext(context.WithoutCancel(ctx), path)
		if startErr := old.Start(); startErr != nil {
			return errors.Join(err, startErr)
		}
		return errors.Join(err, old.Process.Release())
	}
	return fmt.Errorf("restart tray: %w", err)
}
