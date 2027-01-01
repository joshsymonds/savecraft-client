package svcmgr

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	"github.com/joshsymonds/savecraft-client/internal/selfupdate/updatefile"
)

func savedTrayCache(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "APPDATA", "LOCALAPPDATA"} {
		t.Setenv(key, root)
	}
	t.Setenv("SAVECRAFT_CACHE_DIR", "")
	cache := filepath.Join(root, "custom cache")
	profile := envfile.EnvFilePath("savecraft")
	if err := os.MkdirAll(filepath.Dir(profile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profile, []byte("SAVECRAFT_CACHE_DIR= \""+cache+"\"\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return cache
}

func writeTrayFloor(t *testing.T, cache, tray string) {
	t.Helper()
	journal := updatefile.TrayRecordPath(filepath.Join(cache, "updates"), tray)
	if err := os.MkdirAll(filepath.Dir(journal), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, []byte(`{"version":"1.3.0","sha256":"fixture"}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMissingTrayProfileCache(t *testing.T) {
	cache := savedTrayCache(t)
	tray := filepath.Join(t.TempDir(), "savecraft-tray.exe")
	check := func(name, media string, allowed bool) {
		t.Helper()
		err := checkMissingTray("savecraft", tray, media)
		if (err == nil) != allowed {
			t.Errorf("%s: media %s, allowed=%t: %v", name, media, allowed, err)
		}
	}

	check("no journal", "1.2.0", true)
	writeTrayFloor(t, cache, tray)
	check("saved cache", "1.2.0", false)
	check("matching release", "1.3.0", true)
	if os.Getenv("SAVECRAFT_CACHE_DIR") != "" {
		t.Fatal("setup exported the profile setting")
	}

	override := t.TempDir()
	t.Setenv("SAVECRAFT_CACHE_DIR", override)
	check("process overrides profile", "1.2.0", true)
	writeTrayFloor(t, override, tray)
	check("process cache", "1.2.0", false)

	t.Setenv("SAVECRAFT_CACHE_DIR", "")
	profile := envfile.EnvFilePath("savecraft")
	if err := os.Remove(profile); err != nil {
		t.Fatal(err)
	}
	check("no profile", "1.2.0", true)
	if err := os.Mkdir(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	check("unreadable profile", "1.2.0", false)
	if err := os.Remove(profile); err != nil {
		t.Fatal(err)
	}
	writeTrayFloor(t, pluginmgr.DefaultCacheDir("savecraft"), tray)
	check("default cache", "1.2.0", false)
}
