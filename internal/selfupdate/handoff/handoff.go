// Package handoff coordinates replacement through private parent-child pipes.
// The child waits before taking any single-instance lock. A successful Start
// alone does not authorize shutdown, nor does it prove application readiness.
package handoff

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

const (
	marker    = "SAVECRAFT_HANDOFF"
	standby   = 'S'
	activate  = 'A'
	ready     = 'R'
	committed = 'C'
	accepted  = 'K'
	timeout   = 30 * time.Second
)

// Await runs before singleton acquisition. Only children launched for a
// handoff use stdin/stdout. Consume the marker so grandchildren do not.
func Await() (bool, error) {
	if os.Getenv(marker) != "1" {
		return false, nil
	}
	if err := os.Unsetenv(marker); err != nil {
		return false, fmt.Errorf("consume handoff marker: %w", err)
	}
	if _, err := os.Stdout.Write([]byte{standby}); err != nil {
		return false, fmt.Errorf("signal standby: %w", err)
	}
	return true, readSignal(os.Stdin, activate)
}

// Ready gates the event loop on publication. EOF before commit means
// the parent died or could not make the new image the startup target.
func Ready() error {
	defer os.Stdout.Close()
	if _, err := os.Stdout.Write([]byte{ready}); err != nil {
		return fmt.Errorf("signal readiness: %w", err)
	}
	if err := readSignal(os.Stdin, committed); err != nil {
		return err
	}
	if _, err := os.Stdout.Write([]byte{accepted}); err != nil {
		return fmt.Errorf("acknowledge release: %w", err)
	}
	return nil
}

func readSignal(r io.Reader, want byte) error {
	var signal [1]byte
	if _, err := io.ReadFull(r, signal[:]); err != nil {
		return fmt.Errorf("handoff signal %c: %w", want, err)
	}
	if signal[0] != want {
		return errors.New("unexpected handoff signal")
	}
	return nil
}

// Child is a standby process with private lifecycle pipes.
type Child struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out io.ReadCloser
}

// Start launches a replacement and waits for its standby signal.
func Start(cmd *exec.Cmd) (*Child, error) {
	return StartContext(context.Background(), cmd)
}

// StartContext ties only the standby wait to ctx. A prepared child must
// survive the parent's deliberate event loop shutdown.
func StartContext(ctx context.Context, cmd *exec.Cmd) (*Child, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("standby canceled: %w", err)
	}
	cmd.Env = append(cmd.Environ(), marker+"=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("activation pipe: %w", err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		_ = in.Close()
		return nil, fmt.Errorf("readiness pipe: %w", err)
	}
	if err = cmd.Start(); err != nil {
		return nil, fmt.Errorf("launch replacement: %w", err)
	}
	c := &Child{cmd: cmd, in: in, out: out}
	if standbyErr := c.expect(ctx, standby); standbyErr != nil {
		return nil, standbyErr
	}
	return c, nil
}

// Abort terminates and reaps an unconfirmed replacement.
func (c *Child) Abort() {
	_ = c.cmd.Process.Kill() //nolint:errcheck // child may have exited already
	_ = c.cmd.Wait()         //nolint:errcheck // killed or failed child is expected
}

func (c *Child) expect(ctx context.Context, signal byte) error {
	done := make(chan error, 1)
	go func() { done <- readSignal(c.out, signal) }()
	var err error
	select {
	case err = <-done:
		if err == nil {
			err = ctx.Err()
		}
	case <-ctx.Done():
		err = fmt.Errorf("handoff canceled: %w", ctx.Err())
	case <-time.After(timeout):
		err = fmt.Errorf("timeout waiting for handoff signal %c", signal)
	}
	if err != nil {
		c.Abort()
	}
	return err
}

// Activate lets the child acquire the instance lock and waits for readiness.
func (c *Child) Activate() error { return c.Commit(nil) }

// Commit runs publish only after initialization and before the child accepts work.
func (c *Child) Commit(publish func() error) error {
	defer c.in.Close()
	if _, err := c.in.Write([]byte{activate}); err != nil {
		c.Abort()
		return fmt.Errorf("activate replacement: %w", err)
	}
	if err := c.expect(context.Background(), ready); err != nil {
		return err
	}
	defer c.out.Close()
	if publish != nil {
		if err := publish(); err != nil {
			c.Abort()
			return fmt.Errorf("publish ready replacement: %w", err)
		}
	}
	if _, err := c.in.Write([]byte{committed}); err != nil {
		c.Abort()
		return fmt.Errorf("release ready replacement: %w", err)
	}
	// A successful write alone does not prove the child read the release.
	if err := c.expect(context.Background(), accepted); err != nil {
		return fmt.Errorf("confirm replacement release: %w", err)
	}
	return nil
}

// Release detaches a confirmed replacement.
func (c *Child) Release() error {
	if err := c.cmd.Process.Release(); err != nil {
		return fmt.Errorf("release replacement process: %w", err)
	}
	return nil
}

// Wait preserves the service manager’s original process lifetime.
func (c *Child) Wait() error {
	if err := c.cmd.Wait(); err != nil {
		return fmt.Errorf("wait for replacement process: %w", err)
	}
	return nil
}

// PID identifies the replacement to exclude from tray shutdown.
func (c *Child) PID() int { return c.cmd.Process.Pid }
