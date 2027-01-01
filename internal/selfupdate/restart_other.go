//go:build !windows

package selfupdate

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// WithInstance holds the shared profile lock across shutdown, publication
// and rollback. A replacement may share it, but removal needs exclusive access.
func WithInstance(appName string, _ bool, run func() error) error {
	return startInstance(appName, run)
}

// RestartTray publishes the verified tray image on Unix.
func RestartTray(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("publish tray: %w", err)
	}
	return publish(path+stageSuffix, path)
}

const lifetimeEnv = "SAVECRAFT_SERVICE_PIPE"

// InheritLifetime claims descriptor 3 only on an explicit service handoff.
// Do not leak it to unrelated subprocesses (including tray launches).
func InheritLifetime() *os.File {
	if os.Getenv(lifetimeEnv) != "1" {
		return nil
	}
	_ = os.Unsetenv(lifetimeEnv)
	const firstExtraFD = 3
	syscall.CloseOnExec(firstExtraFD)
	return os.NewFile(firstExtraFD, "service-lifetime")
}

func (r *Restart) passLifetime(cmd *exec.Cmd) error {
	writer := r.Inherited
	if writer == nil {
		read, write, err := os.Pipe()
		if err != nil {
			return fmt.Errorf("service lifetime pipe: %w", err)
		}
		r.lifetime, writer = read, write
	}
	cmd.Env = append(cmd.Env, lifetimeEnv+"=1")
	cmd.ExtraFiles = []*os.File{writer}
	return nil
}

func capturePredecessor() func() { return nil }
