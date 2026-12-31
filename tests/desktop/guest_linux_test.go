//go:build savecraft_fixture

package desktop_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Build with the host's Go toolchain. The guest only needs the test binary,
// the matching test seed, signed-install inputs and the existing initramfs.
func TestStageGuest(t *testing.T) {
	dir := os.Getenv("GUEST_STAGE")
	if dir == "" {
		t.Skip("systemd-vm.sh stages the guest")
	}
	f := prepare(t, "")
	write(t, filepath.Join(dir, "seed"), f.key.Seed())
	write(t, filepath.Join(dir, "echo.wasm"), read(t, filepath.Join(f.artifacts, "plugins", "echo.wasm")))
	for _, version := range []string{"1.0.0", "1.1.0"} {
		f.buildDaemon(t, version, filepath.Join(dir, version))
	}
}

func TestSystemdLifecycle(t *testing.T) {
	if os.Getuid() != 1200 || os.Getenv("HOME") != "/home/Deck User" ||
		!strings.Contains(string(read(t, "/proc/cmdline")), "savecraft.disposable=1") {
		t.Fatal("only run inside the isolated systemd-vm.sh guest")
	}
	f := prepare(t, "/fixture")
	f.install(t, "1.0.0")
	active := func() {
		run(t, exec.CommandContext(t.Context(), "systemctl", "--user", "is-active", "savecraft-daemon"))
	}
	active()
	f.uploads(t, nil)
	for _, version := range []string{"1.1.0", ""} {
		f.install(t, version)
		active()
		f.restarted(t)
	}
	f.checkDownloads(t)
	f.remove(t, os.Getenv("XDG_CONFIG_HOME"))
	if _, err := os.Stat(filepath.Join(f.home, ".config/systemd/user/savecraft-daemon.service")); !os.IsNotExist(err) {
		t.Fatal("service unit remains")
	}
}
