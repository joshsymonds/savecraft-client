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
	staged    bool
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

func (r *Restart) reserveTarget(path string, unlock func(), staged bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.child != nil || r.unlock != nil {
		return errors.New("daemon target already reserved")
	}
	r.path, r.unlock, r.staged = path, unlock, staged
	return nil
}

func (r *Restart) releaseTarget() {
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
		r.releaseTarget()
		return err
	}
	return nil
}

func (r *Restart) prepare(ctx context.Context, path string, updated bool) error {
	staged := updated
	if r.unlock != nil {
		if !updated || path != r.path {
			return errors.New("restart differs from reserved daemon target")
		}
		// An update can reserve the already published image instead of a stage.
		staged = r.staged
	} else if updated {
		unlock, err := lockTarget(path)
		if err != nil {
			return err
		}
		r.unlock = unlock
	}
	executable := path
	if staged {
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
		if staged {
			cleanupTempFiles(executable)
		}
		if r.lifetime != nil {
			_ = r.lifetime.Close()
		}
		return fmt.Errorf("prepare daemon child: %w", err)
	}
	r.child, r.path, r.staged = child, path, staged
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
		if r.staged {
			cleanupTempFiles(r.path + stageSuffix)
		}
	}
	r.releaseTarget()
}

// Finish completes startup and reports whether the parent must resume service.
func (r *Restart) Finish() (recoverDaemon bool, err error) {
	r.mu.Lock()
	child := r.child
	if child == nil {
		r.releaseTarget()
		r.mu.Unlock()
		return false, nil
	}
	r.mu.Unlock()
	if r.lifetime != nil {
		defer r.lifetime.Close()
	}
	if r.staged {
		_, err = commitImage(child, r.path, "", publish)
	} else {
		err = child.Activate()
	}
	if err != nil && r.staged {
		cleanupTempFiles(r.path + stageSuffix)
	}
	// The service PID can wait for generations. Let the successor update
	// immediately once the handoff or rollback has finished.
	r.mu.Lock()
	r.releaseTarget()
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
// On failure return the current location of the stopped predecessor.
func commitImage(child *handoff.Child, path, stopped string, restore func(string, string) error) (string, error) {
	// A tray running from the backup survived an earlier failed restore.
	// Keep that image through retries instead of saving the failed release.
	retained := stopped == path+rollbackSuffix
	var previous string
	var published bool
	err := child.Commit(func() error {
		var err error
		if retained {
			previous = stopped
		} else {
			previous, err = savePrevious(path)
			if err != nil {
				return err
			}
		}
		err = publish(path+stageSuffix, path)
		published = err == nil
		return err
	})
	if err != nil && published {
		var restoreErr error
		var recovery string
		if previous == "" {
			// Returning a first install to its staging slot also leaves durable
			// evidence of rollback if the journal cannot be rewritten.
			restoreErr = publish(path, path+stageSuffix)
		} else {
			restoreErr = restore(previous, path)
			recovery = path
		}
		if restoreErr != nil {
			return previous, errors.Join(err, fmt.Errorf("restore prior image: %w", restoreErr))
		}
		return recovery, errors.Join(err, errRolledBack)
	}
	if previous != "" && (!retained || err == nil) {
		if cleanupErr := removeRollback(previous); cleanupErr != nil {
			fmt.Fprintln(os.Stderr, "could not clean up rollback image")
		}
	}
	if err != nil {
		return stopped, fmt.Errorf("commit replacement: %w", err)
	}
	return "", nil
}

func detach(child *handoff.Child) error {
	if err := child.Release(); err != nil {
		return fmt.Errorf("detach replacement: %w", err)
	}
	return nil
}

type trayHandoff struct {
	// stop returns the stopped image's recovery path, or "" if no tray ran.
	stop     func(string, int) (string, error)
	restore  func(string, string) error
	relaunch func(context.Context, string) error
}

func (h trayHandoff) restart(ctx context.Context, path string) error {
	staged := path + stageSuffix
	// #nosec G204 -- the verified stage beside the locally configured tray.
	child, err := handoff.StartContext(ctx, exec.CommandContext(context.WithoutCancel(ctx), staged))
	if err != nil {
		return fmt.Errorf("launch new tray: %w", err)
	}
	stopped, err := h.stop(path, child.PID())
	if err != nil {
		child.Abort()
		return fmt.Errorf("stop tray: %w", err)
	}
	// Once the old tray has stopped, complete publication or restore it.
	recovery, err := commitImage(child, path, stopped, h.restore) //nolint:contextcheck // Finish despite shutdown.
	if err == nil {
		return detach(child)
	}
	if stopped != "" && recovery != "" {
		return errors.Join(err, h.relaunch(context.WithoutCancel(ctx), recovery))
	}
	return fmt.Errorf("restart tray: %w", err)
}

func relaunchTray(ctx context.Context, path string) error {
	old := exec.CommandContext(ctx, path)
	if err := old.Start(); err != nil {
		return fmt.Errorf("relaunch previous tray: %w", err)
	}
	if err := old.Process.Release(); err != nil {
		return fmt.Errorf("detach previous tray: %w", err)
	}
	return nil
}
