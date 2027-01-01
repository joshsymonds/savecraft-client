package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
)

// echoStillWorks proves the runner (and thus the long-lived daemon) survives a
// hostile plugin: a normal plugin must still parse on the same runner.
func echoStillWorks(ctx context.Context, t *testing.T, runner *WazeroRunner) {
	t.Helper()
	wasm := buildPlugin(t, pluginPath("echo"))
	if err := runner.LoadPlugin(ctx, "echo", wasm, nil); err != nil {
		t.Fatalf("load echo after hostile plugin: %v", err)
	}
	state, err := runner.Run(ctx, "echo", "test.sav", []byte("Alice\nx"), nil)
	if err != nil {
		t.Fatalf("echo run after hostile plugin: %v", err)
	}
	if state == nil || state.Identity.SaveName != "Alice" {
		t.Fatalf("echo produced unexpected state: %+v", state)
	}
}

func TestWazeroRunner_InfiniteLoop_TimesOut(t *testing.T) {
	ctx := context.Background()

	runner, err := NewWazeroRunner(ctx, WithParseTimeout(1*time.Second))
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}
	defer runner.Close(ctx)

	wasm := buildPlugin(t, pluginPath("loop"))
	if err := runner.LoadPlugin(ctx, "loop", wasm, nil); err != nil {
		t.Fatalf("load loop: %v", err)
	}

	start := time.Now()
	_, runErr := runner.Run(ctx, "loop", "x.sav", []byte("data"), nil)
	elapsed := time.Since(start)

	if runErr == nil {
		t.Fatal("expected an error from a non-terminating plugin")
	}
	if elapsed > 15*time.Second {
		t.Fatalf("Run took %v — timeout did not unwind the guest", elapsed)
	}

	// Daemon must remain usable for a subsequent parse.
	echoStillWorks(ctx, t, runner)
}

func TestWazeroRunner_MemoryHog_FailsGracefully(t *testing.T) {
	ctx := context.Background()

	// 2048 pages = 128 MiB: comfortably fits the tiny echo plugin + Go wasm
	// runtime, far below what the hog plugin allocates.
	runner, err := NewWazeroRunner(ctx, WithMemoryLimitPages(2048))
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}
	defer runner.Close(ctx)

	wasm := buildPlugin(t, pluginPath("hog"))
	if err := runner.LoadPlugin(ctx, "hog", wasm, nil); err != nil {
		t.Fatalf("load hog: %v", err)
	}

	_, runErr := runner.Run(ctx, "hog", "x.sav", []byte("data"), nil)
	if runErr == nil {
		t.Fatal("expected an error when plugin exceeds the memory cap")
	}
	// The cap hit must surface as a structured resource_limit error (the
	// daemon forwards it as PARSE_ERROR_TYPE_RESOURCE_LIMIT), not as an
	// opaque trap that would be reported as a generic parse error.
	var pluginErr *daemon.PluginError
	if !errors.As(runErr, &pluginErr) {
		t.Fatalf("expected *daemon.PluginError, got %T: %v", runErr, runErr)
	}
	if pluginErr.Type != daemon.PluginErrorTypeResourceLimit {
		t.Fatalf("errorType = %q, want %q (%v)", pluginErr.Type, daemon.PluginErrorTypeResourceLimit, runErr)
	}
	if !strings.Contains(pluginErr.Message, "128 MiB") {
		t.Fatalf("message should name the cap: %q", pluginErr.Message)
	}

	// The over-allocation must not have killed the daemon.
	echoStillWorks(ctx, t, runner)
}

func TestWazeroRunner_ContextCancel_AbortsPromptly(t *testing.T) {
	ctx := context.Background()

	// Long parse timeout so it's the parent-context cancel — not the timeout —
	// that aborts the run.
	runner, err := NewWazeroRunner(ctx, WithParseTimeout(60*time.Second))
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}
	defer runner.Close(ctx)

	wasm := buildPlugin(t, pluginPath("loop"))
	if err := runner.LoadPlugin(ctx, "loop", wasm, nil); err != nil {
		t.Fatalf("load loop: %v", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	go func() {
		time.Sleep(1 * time.Second)
		cancel()
	}()

	start := time.Now()
	_, runErr := runner.Run(runCtx, "loop", "x.sav", []byte("data"), nil)
	elapsed := time.Since(start)

	if runErr == nil {
		t.Fatal("expected an error when parent context is canceled")
	}
	if elapsed > 15*time.Second {
		t.Fatalf("Run took %v after cancel — guest was not unwound", elapsed)
	}
}

func TestRejectAmbiguousSnapshot(t *testing.T) {
	for _, line := range []string{
		`{"type":"result","sections":{}}`,
		`{"type":"result","identity":{},"sections":{}}`,
		`{"type":"result","identity":{"gameId":"g"},"sections":{"a":{"data":[]},"\u0061":{"data":{}}}}`,
	} {
		if s, err := (&WazeroRunner{}).parsePluginOutput(strings.NewReader(line), nil); err == nil || s != nil {
			t.Errorf("accepted partial snapshot %s", line)
		}
	}
}

func TestRejectUnresolvedImportBeforeCommit(t *testing.T) {
	ctx := t.Context()
	wr, err := NewWazeroRunner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer wr.Close(ctx)
	// (module (import "x" "y" (func)) (export "_start" (func 0)))
	wasm := []byte("\x00asm\x01\x00\x00\x00\x01\x04\x01\x60\x00\x00" +
		"\x02\x07\x01\x01x\x01y\x00\x00\x07\x0a\x01\x06_start\x00\x00")
	commit := false
	err = wr.LoadPluginWithCommit(ctx, "bad", wasm, nil, func() error { commit = true; return nil })
	if err == nil || !strings.Contains(err.Error(), "instantiate plugin") || commit {
		t.Fatalf("unresolved import: commit=%v err=%v", commit, err)
	}
}

func TestGuestLogDrainsNoise(t *testing.T) {
	var log guestLog
	noise := make([]byte, 1<<20)
	for _, chunk := range [][]byte{noise, []byte("memory allocation"), []byte(" of 999 bytes failed"), noise} {
		if n, err := log.Write(chunk); err != nil || n != len(chunk) {
			t.Fatalf("write %d, %v", n, err)
		}
	}
	if !log.oom || len(log.String()) >= len(noise) {
		t.Fatal("unbounded log or lost allocation marker")
	}
}
