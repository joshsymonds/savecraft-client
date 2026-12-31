package svcmgr

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
)

func TestInstallLinuxPaths(t *testing.T) {
	const secret = "savecraft-test-secret-7cb84e19"
	for _, custom := range []bool{false, true} {
		home := t.TempDir() + "/Deck User"
		config, data, cache := home+"/config files", home+"/data", home+"/cache"
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", config)
		t.Setenv("XDG_DATA_HOME", data)
		t.Setenv("XDG_CACHE_HOME", cache)
		t.Setenv("SAVECRAFT_CACHE_DIR", "")
		plugins := data + "/test/plugins"
		if custom {
			plugins = home + "/custom %h"
			if err := os.MkdirAll(config+"/test", 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(
				config+"/test/env",
				[]byte("SAVECRAFT_CACHE_DIR="+plugins+"\nSECRET="+secret+"\n"),
				0644,
			); err != nil {
				t.Fatal(err)
			}
		}
		exe := home + "/.local/bin/testd"
		err := install(
			Config{Name: "testd", AppName: "test"},
			exe,
			func(string, ...string) ([]byte, error) { return nil, nil },
		)
		if err != nil {
			t.Fatal(err)
		}
		unit, err := os.ReadFile(config + "/systemd/user/testd.service")
		if err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{config + "/test", cache + "/test", plugins, plugins + "/updates", filepath.Dir(exe)} {
			if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
				t.Fatalf("missing %s", dir)
			}
		}
		wantWritable := map[string]bool{}
		for _, dir := range []string{config + "/test", cache + "/test", filepath.Dir(exe), plugins} {
			wantWritable[`"`+strings.ReplaceAll(dir, "%", "%%")+`"`] = true
		}
		if got := writableOperands(string(unit)); !maps.Equal(got, wantWritable) {
			t.Errorf("ReadWritePaths got %v, want %v", got, wantWritable)
		}
		for _, want := range []string{`ExecStart="` + exe + `" run`, "EnvironmentFile=-" + config + "/test/env", `"XDG_DATA_HOME=` + data + `"`, "ProtectSystem=strict"} {
			if !strings.Contains(string(unit), want) {
				t.Errorf("missing %s in %s", want, unit)
			}
		}
		if strings.Contains(string(unit), secret) {
			t.Fatal("env contents in unit")
		}
		if custom {
			fi, err := os.Stat(config + "/test/env")
			if err != nil || fi.Mode().Perm() != 0600 {
				t.Fatal("env was not made private")
			}
		}
	}
}

func writableOperands(unit string) map[string]bool {
	// Keep the fixture's quoted paths intact and include unquoted extras.
	word := regexp.MustCompile(`"[^"]*"|\S+`)
	paths := map[string]bool{}
	inService := false
	for line := range strings.Lines(unit) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			inService = line == "[Service]"
		}
		key, value, ok := strings.Cut(line, "=")
		if !inService || !ok || strings.TrimSpace(key) != "ReadWritePaths" {
			continue
		}
		if strings.TrimSpace(value) == "" {
			clear(paths) // An empty assignment resets the list.
		}
		for _, path := range word.FindAllString(value, -1) {
			paths[path] = true
		}
	}
	return paths
}

func TestInstallInterruptedPluginCache(t *testing.T) {
	clearServiceEnvironment(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	// Only the application-owned default identifies an empty game folder
	// as possible residue. Custom caches need an actual stage or parser.
	dir := pluginmgr.DefaultCacheDir("test")
	game := filepath.Join(dir, "d2r")
	if err := os.MkdirAll(game, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		valid bool
	}{
		{"", true},
		{".parser-123456", true},
		{".parser-notes", false},
		{"version.txt", false},
		{"notes", false},
	} {
		if tc.name != "" {
			file := filepath.Join(game, tc.name)
			if err := os.WriteFile(file, nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		err := install(Config{Name: "testd", AppName: "test"}, home+"/.local/bin/testd",
			func(string, ...string) ([]byte, error) { return nil, nil })
		if (err == nil) != tc.valid {
			t.Errorf("cache entry %q, expected valid=%v, got %v", tc.name, tc.valid, err)
		}
		if tc.name != "" {
			if err := os.Remove(filepath.Join(game, tc.name)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestReinstallWithPluginCache(t *testing.T) {
	clearServiceEnvironment(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := home + "/custom plugins"
	t.Setenv("SAVECRAFT_CACHE_DIR", dir)
	reinstall := func() error {
		return install(Config{Name: "testd", AppName: "test"}, home+"/.local/bin/testd",
			func(string, ...string) ([]byte, error) { return nil, nil })
	}
	game := filepath.Join(dir, "game")
	if err := os.MkdirAll(game, 0700); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(game, ".parser-123")
	if err := os.WriteFile(stage, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := reinstall(); err != nil {
		t.Fatalf("interrupted first custom install: %v", err)
	}
	if err := os.Remove(stage); err != nil {
		t.Fatal(err)
	}
	if err := pluginmgr.NewCache(dir).Write("game", "1", []byte("parser"), []byte("signature")); err != nil {
		t.Fatal(err)
	}
	if err := reinstall(); err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(dir, "game", "notes")
	if err := os.WriteFile(notes, []byte("personal"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := reinstall(); err == nil {
		t.Error("unrelated file alongside a valid generation accepted")
	}
	if err := os.Remove(notes); err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(dir, "game", "parser.cache")
	if err := os.Rename(current, home+"/other"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home+"/other", current); err != nil {
		t.Fatal(err)
	}
	if err := reinstall(); err == nil {
		t.Fatal("accepted redirected parser")
	}
}

func TestRelativeDataHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "relative")
	t.Setenv("SAVECRAFT_CACHE_DIR", "")
	if got := pluginmgr.DefaultCacheDir("test"); got != home+"/.local/share/test/plugins" {
		t.Error(got)
	}
}

func TestInstallRejectsBroadCache(t *testing.T) {
	clearServiceEnvironment(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.Symlink(home, home+"/alias"); err != nil {
		t.Fatal(err)
	}
	documents := filepath.Join(home, "Documents")
	for _, name := range []string{"Taxes", "Photos"} {
		if err := os.MkdirAll(filepath.Join(documents, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, cache := range []string{home, home + "/alias", "/", home + "/.config", "relative", documents} {
		t.Setenv("SAVECRAFT_CACHE_DIR", cache)
		err := install(
			Config{Name: "testd", AppName: "test"},
			home+"/bin/testd",
			func(string, ...string) ([]byte, error) {
				t.Fatalf("systemctl called for cache %q", cache)
				return nil, nil
			},
		)
		if err == nil {
			t.Errorf("allowed broad write access for %q", cache)
		}
	}
}
