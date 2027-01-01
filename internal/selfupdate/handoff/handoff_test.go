package handoff

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestChildProcess(_ *testing.T) {
	mode := os.Getenv("HANDOFF_FIXTURE")
	if mode == "" {
		return
	}
	if mode == "exit" {
		os.Exit(0)
	}
	if mode == "wrong" {
		_, _ = os.Stdout.Write([]byte("!"))
		os.Exit(0)
	}
	replacement, err := Await()
	if err != nil || !replacement || os.Getenv(marker) != "" {
		os.Exit(2)
	}
	if mode == "failed" {
		os.Exit(1)
	}
	if mode == "unacknowledged" {
		// Reach the publication boundary, then exit without accepting work.
		if _, err = os.Stdout.Write([]byte{ready}); err != nil || readSignal(os.Stdin, committed) != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}
	if Ready() != nil {
		os.Exit(3)
	}
	os.Exit(0)
}

func TestChildSignals(t *testing.T) {
	t.Setenv(marker, "")
	t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	if child, err := Await(); child || err != nil {
		t.Fatalf("ordinary launch: %t %v", child, err)
	}
	for _, mode := range []string{"exit", "wrong", "failed", "unpublished", "unacknowledged", "ready"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("HANDOFF_FIXTURE", mode)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			c, err := Start(exec.CommandContext(ctx, os.Args[0], "-test.run=^TestChildProcess$"))
			if mode == "exit" || mode == "wrong" {
				if err == nil {
					c.Abort()
					t.Fatal("accepted false standby")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.PID() <= 0 {
				t.Error("no child PID")
			}
			if mode == "unpublished" {
				if err = c.Commit(func() error { return os.ErrPermission }); !errors.Is(err, os.ErrPermission) {
					t.Fatal(err)
				}
				return
			}
			if mode == "unacknowledged" {
				published := false
				err = c.Commit(func() error { published = true; return nil })
				if !published || !errors.Is(err, io.EOF) || c.cmd.ProcessState == nil {
					t.Fatalf("expected exit without acceptance after publication, got %v", err)
				}
				return
			}
			err = c.Activate()
			if mode == "failed" {
				if err == nil {
					t.Error("accepted failed startup")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = c.Wait(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCanceledStandbyDoesNotLaunch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestChildProcess$")
	if child, err := StartContext(ctx, cmd); child != nil || cmd.Process != nil || !errors.Is(err, context.Canceled) {
		if child != nil {
			child.Abort()
		}
		t.Fatalf("launched after shutdown: %v %v", cmd.Process, err)
	}
}

func TestLaunchErrors(t *testing.T) {
	if _, err := Start(exec.Command(t.TempDir() + "/absent")); err == nil {
		t.Error("started absent binary")
	}
	cmd := exec.Command(os.Args[0])
	cmd.Stdout = os.Stdout
	if _, err := Start(cmd); err == nil {
		t.Error("started without signal pipe")
	}
	cmd.Stdin = os.Stdin
	if _, err := Start(cmd); err == nil {
		t.Error("started without activation pipe")
	}
	if err := readSignal(strings.NewReader("!"), ready); err == nil {
		t.Error("accepted garbage")
	}
}
