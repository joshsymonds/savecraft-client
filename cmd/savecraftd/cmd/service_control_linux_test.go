package cmd

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
	"github.com/joshsymonds/savecraft-client/internal/localapi"
	"github.com/joshsymonds/savecraft-client/internal/selfupdate/handoff"
	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

func TestPlainRestartWithoutUserBus(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir) // No systemctl or user manager available to the daemon.
	t.Setenv("HOME", dir)
	t.Setenv("SAVECRAFT_TEST_RESTART_IMAGE", os.Args[0])
	binary := filepath.Join(dir, "daemon")
	const script = `#!/bin/sh
[ "$1" = run ] || exit 1
exec "$SAVECRAFT_TEST_RESTART_IMAGE" -test.run=^TestPlainRestartChild$
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}

	api := localapi.NewServer("127.0.0.1:0", nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	loop, stop := context.WithCancel(ctx)
	defer stop()
	life := &updateLifecycle{binary: binary, stop: stop}
	d := daemon.New(daemon.Config{Version: "1"}, nil, nil, nil, nil, nil, nil, nil)
	life.wireRestart(loop, d, api, svcmgr.Config{Name: "fixture"}, "")
	if err := api.Start("1"); err != nil {
		t.Fatal(err)
	}
	defer api.Shutdown(ctx)
	if err := localapi.NewClient("http://" + api.Addr()).Restart(ctx); err != nil {
		life.restart.Cancel()
		t.Fatal(err)
	}
	if loop.Err() == nil || ctx.Err() != nil {
		life.restart.Cancel()
		t.Fatal("old event loop still running after restart")
	}
	if recoverDaemon, err := life.restart.Finish(); err != nil || recoverDaemon {
		t.Fatalf("handoff failed: recover=%t err=%v", recoverDaemon, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "running")); err != nil {
		t.Fatal("successor did not run")
	}
}

func TestPlainRestartChild(t *testing.T) {
	if os.Getenv("SAVECRAFT_TEST_RESTART_IMAGE") != os.Args[0] {
		return
	}
	replacement, err := handoff.Await()
	if err != nil {
		t.Fatal(err)
	}
	if !replacement {
		t.Fatal("missing handoff")
	}
	if err := handoff.Ready(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), "running"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	os.Exit(0) // stdout was the handoff pipe.
}

func TestStopWaitsForServiceJob(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	const script = `#!/bin/sh
[ "$*" = "--user stop fixture-daemon.service" ] || exit 1
[ -f "$HOME/allow" ] || exit 2
# Simulate a stop job waiting on the last replacement in the cgroup.
sleep .1 || exit 3
: > "$HOME/stopped"
`
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	unit := filepath.Join(dir, ".config/systemd/user/fixture-daemon.service")
	if err := os.MkdirAll(filepath.Dir(unit), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("[Service]\nRestart=always\n"), 0600); err != nil {
		t.Fatal(err)
	}
	api := localapi.NewServer("127.0.0.1:0", nil)
	shutdown := make(chan struct{}, 1)
	api.SetShutdownFunc(func() { shutdown <- struct{}{} })
	if err := api.Start("fixture"); err != nil {
		t.Fatal(err)
	}
	defer api.Shutdown(t.Context())
	_, port, err := net.SplitHostPort(api.Addr())
	if err != nil {
		t.Fatal(err)
	}
	stop := func() error {
		cmd := buildStopCommand(svcmgr.Config{Name: "fixture-daemon"}, port)
		return cmd.RunE(cmd, nil)
	}
	if err := stop(); err == nil {
		t.Fatal("reported success after failed stop")
	}
	if err := os.WriteFile(filepath.Join(dir, "allow"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "stopped")); err != nil {
		t.Fatal("returned before the service stop job completed")
	}
	// A manual launch without systemd still accepts the local shutdown request.
	if err := os.Remove(unit); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-shutdown:
	case <-time.After(time.Second):
		t.Fatal("manual daemon did not receive shutdown")
	}
}
