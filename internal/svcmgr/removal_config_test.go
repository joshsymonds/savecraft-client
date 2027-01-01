package svcmgr

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
)

func setupRegistration(t *testing.T, path, setting string) string {
	t.Helper()
	if err := envfile.Write(path, map[string]string{
		"SAVECRAFT_SERVER_URL":      "http://127.0.0.1:1",
		"SAVECRAFT_AUTH_TOKEN":      "fixture-token",
		"SAVECRAFT_SOURCE_UUID":     "12345678-1234-4123-8123-123456789012",
		"SAVECRAFT_REGISTRATION_ID": "fixture-generation",
		setting:                     "preserve=this setting",
	}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(before)
}

// Both the MSI helper and Unix service removal plan the profile before shutdown.
func TestRemovalPreservedSetting(t *testing.T) {
	for _, key := range []string{"SAVECRAFT_FIXTURE_SETTING", "FIXTURE_SETTING"} {
		t.Run(key, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			paths := UninstallPaths{ConfigDir: filepath.Join(home, "config"), DataDir: filepath.Join(home, "data")}
			path := filepath.Join(paths.ConfigDir, "env")
			before := setupRegistration(t, path, key)
			for attempt := range 2 {
				plan, err := planRemoval(paths)
				if err != nil {
					t.Fatal(err)
				}
				if attempt == 0 || key == "FIXTURE_SETTING" {
					if len(plan.vars) != 2 || plan.vars["SAVECRAFT_AUTH_TOKEN"] != "fixture-token" ||
						plan.vars["SAVECRAFT_SERVER_URL"] != "http://127.0.0.1:1" {
						t.Fatal("incorrect deregistration fields")
					}
				} else if len(plan.vars) != 0 {
					t.Fatal("reused removed credentials")
				}
				if err := plan.cleanup(); err != nil {
					t.Fatal(err)
				}
				after, err := os.ReadFile(path)
				if key == "FIXTURE_SETTING" {
					if err != nil || string(after) != before {
						t.Fatal("lost shared profile")
					}
				} else if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("verified profile remains")
				}
			}
		})
	}
}

// A cache filename does not prove ownership. As with config_cache.json,
// leave neighboring files alone when removing a verified registration.
func TestRemovalPreservesRevisionCacheNeighbor(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	paths := UninstallPaths{ConfigDir: filepath.Join(home, "config"), DataDir: filepath.Join(home, "data")}
	env := filepath.Join(paths.ConfigDir, "env")
	setupRegistration(t, env, "SAVECRAFT_FIXTURE_SETTING")
	cache := filepath.Join(paths.ConfigDir, "save_revisions.json")
	if err := os.WriteFile(cache, []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	plan, err := planRemoval(paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(env); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("registration was not removed")
	}
	if data, err := os.ReadFile(cache); err != nil || string(data) != "preserve" {
		t.Fatal("removed unverified cache neighbor")
	}
}
