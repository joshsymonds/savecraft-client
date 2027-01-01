package svcmgr

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestMigrateLoginUnitWithCache(t *testing.T) {
	cfg, _ := removalFixture(t)
	clearServiceEnvironment(t)
	home := os.Getenv("HOME")
	exe := filepath.Join(home, ".local/bin", cfg.Name)
	t.Setenv("SAVECRAFT_STATUS_PORT", "9182")
	login := unitFilePath(cfg)
	calls := 0
	run := func(string, ...string) ([]byte, error) { calls++; return nil, nil }
	if err := install(cfg, exe, run); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(login)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", home+"/new-config")
	t.Setenv("XDG_CACHE_HOME", home+"/new-cache")
	unit := unitFilePath(cfg)
	writeFixture(t, login, strings.Replace(string(original), "[Service]", "[Service]\nExecStop=/bin/false", 1))
	calls = 0
	if err := install(cfg, exe, run); err == nil || calls != 0 {
		t.Fatalf("modified unit accepted, err=%v calls=%d", err, calls)
	}
	if _, err := os.Stat(unit); !os.IsNotExist(err) {
		t.Fatalf("unexpected publication: %v", err)
	}
	writeFixture(t, login, string(original))
	if err := install(cfg, exe, run); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(login); err != nil || target != unit {
		t.Fatalf("login link = %q, %v", target, err)
	}
	content, err := os.ReadFile(unit)
	if err != nil || !writableOperands(string(content))[home+"/new-cache/savecraft"] {
		t.Fatalf("new cache missing: %s, %v", content, err)
	}
}

func TestServiceSharedExecutableDirectory(t *testing.T) {
	cfg, paths := removalFixture(t)
	clearServiceEnvironment(t)
	t.Setenv("SAVECRAFT_STATUS_PORT", "")
	home := os.Getenv("HOME")
	bin := home + "/Downloads"
	exe := filepath.Join(bin, cfg.Name)
	writeFixture(t, exe, "fixture")
	writeFixture(t, exe+".update.lock", "")
	writeFixture(t, filepath.Join(bin, "notes"), "personal")
	plugins := home + "/custom plugins"
	writeFixture(t, filepath.Join(paths.ConfigDir, "env"), "SAVECRAFT_CACHE_DIR="+plugins+"/\n")
	run := func(string, ...string) ([]byte, error) { return nil, nil }
	for _, shared := range []bool{true, false} {
		if !shared {
			if err := os.Remove(filepath.Join(bin, "notes")); err != nil {
				t.Fatal(err)
			}
		}
		if err := install(cfg, exe, run); err != nil {
			t.Fatal(err)
		}
		unit, err := os.ReadFile(unitFilePath(cfg))
		if err != nil {
			t.Fatal(err)
		}
		writable := writableOperands(string(unit))
		if writable[unitWord(bin)] == shared || !writable[unitWord(plugins)] || writable[unitWord(plugins+"/")] {
			t.Fatalf("shared=%v, unexpected writable paths %v", shared, writable)
		}
	}
	if err := os.Symlink(home, home+"/redirect"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{home + "/redirect/", home + "/../", home + "//nested/", "/"} {
		writeFixture(t, filepath.Join(paths.ConfigDir, "env"), "SAVECRAFT_CACHE_DIR="+bad+"\n")
		if err := install(cfg, exe, run); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

// Run the control and removal paths from the same architecture-named image.
func TestPublishedServiceExecutable(t *testing.T) {
	const marker = "SAVECRAFT_TEST_PUBLISHED_IMAGE"
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv(marker) != self {
		clearServiceEnvironment(t)
		t.Setenv("SAVECRAFT_STATUS_PORT", "")
		_, paths := installedRemovalFixture(t)
		image := paths.Binary + "-linux-" + runtime.GOARCH
		if err := os.Rename(paths.Binary, image); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), image, "-test.run=^TestPublishedServiceExecutable$")
		cmd.Env = append(os.Environ(), marker+"="+image)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("published image: %v\n%s", err, out)
		}
		return
	}
	cfg, _ := removalFixtureAt(t, os.Getenv("HOME"))
	unit := unitFilePath(cfg)
	var calls []string
	run := func(_ string, args ...string) ([]byte, error) {
		calls = append(calls, args[1])
		return []byte("FragmentPath=" + unit + "\nActiveState=inactive\nDropInPaths=\n"), nil
	}
	for _, action := range []string{"install", "start"} {
		if err := control(cfg, action, run); err != nil {
			t.Fatal(err)
		}
	}
	original, err := os.ReadFile(unit)
	if err != nil {
		t.Fatal(err)
	}
	calls = nil
	writeFixture(t, unit, strings.Replace(string(original), self, self+"-other", 1))
	if err := fixtureUninstall(t, cfg, io.Discard, run, nil); err == nil || len(calls) != 0 {
		t.Fatalf("accepted other executable, err=%v calls=%v", err, calls)
	}
	writeFixture(t, unit, string(original))
	if err := fixtureUninstall(t, cfg, io.Discard, run, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(calls, " "), "disable stop") {
		t.Fatalf("missing service shutdown: %v", calls)
	}
	if _, err := os.Stat(unit); !os.IsNotExist(err) {
		t.Fatalf("unit retained: %v", err)
	}
	if _, err := os.Stat(self); err != nil {
		t.Fatalf("lost manual download: %v", err)
	}
}
