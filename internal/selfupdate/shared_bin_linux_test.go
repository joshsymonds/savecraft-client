package selfupdate

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

func TestSharedBinServiceUpdate(t *testing.T) {
	cfg := svcmgr.Config{Name: "savecraft-daemon", AppName: "savecraft"}
	const marker = "SAVECRAFT_TEST_SHARED_BIN_INSTALL"
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv(marker) == self {
		if err := svcmgr.Control(cfg, "install"); err != nil {
			t.Fatal(err)
		}
		return
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "SAVECRAFT_CACHE_DIR", "SAVECRAFT_STATUS_PORT"} {
		t.Setenv(key, "")
	}
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	// A second executable makes this a shared PATH directory. Use it as
	// the only systemctl reachable by the installer in the child process.
	sibling := filepath.Join(bin, "systemctl")
	const stub = "#!/bin/sh\nexit 0\n"
	if err := os.WriteFile(sibling, []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	image, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	command := filepath.Join(bin, cfg.Name)
	if err := os.WriteFile(command, image, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), command, "-test.run=^TestSharedBinServiceUpdate$")
	cmd.Env = append(os.Environ(), marker+"="+command)
	if out, installErr := cmd.CombinedOutput(); installErr != nil {
		t.Fatalf("install: %v\n%s", installErr, out)
	}
	unit, err := os.ReadFile(filepath.Join(home, ".config/systemd/user", cfg.Name+".service"))
	if err != nil {
		t.Fatal(err)
	}
	target, err := filepath.EvalSymlinks(command)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"ProtectHome=read-only", "ProtectSystem=strict",
		"ExecStart=" + target + " run",
		"ReadWritePaths=%h/.config/savecraft %h/.cache/savecraft " + filepath.Dir(target),
	} {
		if !strings.Contains(string(unit), "\n"+line+"\n") {
			t.Fatalf("missing %q in unit:\n%s", line, unit)
		}
	}
	if filepath.Dir(target) == bin {
		t.Fatal("shared PATH directory granted write access")
	}

	// Model the read-only parent while exercising signed download, locking,
	// staging, readiness and atomic publication against the service image.
	if err := os.Chmod(bin, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(bin, 0700); err != nil {
			t.Error(err)
		}
	})
	t.Setenv("SAVECRAFT_TEST_REPLACEMENT", "ready")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	updater := signedComponents(t, "3", "daemon-only", image, nil)
	var restart Restart
	updater.SetRestart(&restart)
	// The shared signedComponents fixture uses this manifest key on all hosts.
	release, err := updater.Check(t.Context(), "2", windowsPlatform)
	if err != nil {
		t.Fatal(err)
	}
	if err := updater.Apply(t.Context(), release.Daemon, target); err != nil {
		t.Fatal(err)
	}
	if _, lockErr := os.Stat(target + ".update.lock"); lockErr != nil {
		t.Fatalf("missing adjacent update lock: %v", lockErr)
	}
	staged, err := os.Stat(target + stageSuffix)
	if err != nil {
		t.Fatal(err)
	}
	if err := restart.Prepare(target, true); err != nil {
		t.Fatal(err)
	}
	if retry, finishErr := restart.Finish(); retry || finishErr != nil {
		t.Fatalf("handoff: retry=%v err=%v", retry, finishErr)
	}
	if live, statErr := os.Stat(command); statErr != nil || !os.SameFile(staged, live) {
		t.Fatalf("installed command did not follow publication: %v", statErr)
	}
	if got, readErr := os.ReadFile(sibling); readErr != nil || string(got) != stub {
		t.Fatalf("changed unrelated executable: %v", readErr)
	}
}
