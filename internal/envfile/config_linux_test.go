package envfile_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
)

// Match install.sh even when the daemon starts in a different working directory.
func TestInstallerConfigFallback(t *testing.T) {
	home := filepath.Join(t.TempDir(), "profile with spaces")
	t.Setenv("HOME", home)
	want := filepath.Join(home, ".config", "savecraft", "env")
	for _, xdg := range []string{"", "relative/config"} {
		t.Setenv("XDG_CONFIG_HOME", xdg)
		if got := envfile.EnvFilePath("savecraft"); got != want {
			t.Errorf("XDG_CONFIG_HOME=%q resolved to %q, want %q", xdg, got, want)
		}
	}
}

func TestSecureRejectsHardLinkedFile(t *testing.T) {
	dir := t.TempDir()
	save, path := filepath.Join(dir, "save"), filepath.Join(dir, "env")
	if err := os.WriteFile(save, []byte("unrelated"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(save, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(save, path); err != nil {
		t.Fatal(err)
	}
	if err := envfile.Secure(path); err == nil {
		t.Error("accepted unrelated file")
	}
	info, err := os.Stat(save)
	if err != nil || info.Mode().Perm() != 0644 {
		t.Fatal("changed unrelated permissions", err)
	}
}
