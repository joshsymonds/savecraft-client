package svcmgr

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRemovalSharedProfile(t *testing.T) {
	cfg, paths := removalFixture(t)
	legacy := filepath.Join(paths.ConfigDir, "env")
	writeFixture(t, legacy, "SAVECRAFT_AUTH_TOKEN=old-token\n")
	xdg := filepath.Join(os.Getenv("HOME"), "xdg")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	path := filepath.Join(xdg, cfg.AppName, "env")
	before := setupRegistration(t, path, "FIXTURE_SETTING")
	for range 2 {
		var out strings.Builder
		checked, called := false, false
		run := func(name string, args ...string) ([]byte, error) {
			checked = true
			return noUserUnit(name, args...)
		}
		system := removalSystem{proc: t.TempDir(), run: run, noService: true}
		err := doUninstall(cfg, &out, system, func(vars map[string]string) {
			if !checked || called || vars["SAVECRAFT_AUTH_TOKEN"] != "fixture-token" {
				t.Fatal("unexpected remote attempt")
			}
			called = true
		})
		if err != nil || !called {
			t.Fatalf("removal error=%v called=%v", err, called)
		}
		if !strings.Contains(out.String(), "Shared configuration and local credentials remain") ||
			strings.Contains(out.String(), "fixture-") || strings.Contains(out.String(), "preserve=this") {
			t.Fatal("missing or unsafe shared profile status")
		}
		for file, want := range map[string]string{path: before, legacy: "SAVECRAFT_AUTH_TOKEN=old-token\n"} {
			if data, err := os.ReadFile(file); err != nil || string(data) != want {
				t.Fatal("changed current or legacy profile")
			}
		}
	}
}

func TestRemovalAmbiguousSharedProfile(t *testing.T) {
	const header = "# Daemon configuration\n\n"
	const settings = "FIXTURE_SETTING=preserve\n"
	const token = "SAVECRAFT_AUTH_TOKEN=fixture\n"
	const server = "SAVECRAFT_SERVER_URL=https://fixture.invalid\n"
	const source = "SAVECRAFT_SOURCE_UUID=fixture-source\n"
	const complete = header + settings + token + server + source
	for name, contents := range map[string]string{
		"no setup header":  settings + token + server + source,
		"missing source":   header + settings + token + server,
		"missing server":   header + settings + token + source,
		"empty token":      header + settings + source + server + "SAVECRAFT_AUTH_TOKEN= \n",
		"duplicate server": complete + "SAVECRAFT_SERVER_URL=https://other.invalid\n",
		"duplicate token":  complete + token,
		"duplicate source": complete + source,
		"invalid server":   header + settings + token + source + "SAVECRAFT_SERVER_URL=garbage\n",
		"invalid key":      complete + "=unknown\n",
		"malformed":        complete + "no assignment\n",
		"binary":           complete + "OTHER=bad\x00value\n",
		"redirect":         complete,
	} {
		t.Run(name, func(t *testing.T) {
			cfg, paths := removalFixture(t)
			path := filepath.Join(paths.ConfigDir, "env")
			if name == "redirect" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(t.TempDir(), "other")
				linkFixture(t, path, target)
				path = target
			}
			writeFixture(t, path, contents)
			writeRemovalUnit(t, cfg)
			err := fixtureUninstall(t, cfg, io.Discard,
				func(string, ...string) ([]byte, error) { t.Fatal("service touched"); return nil, nil },
				func(map[string]string) { t.Fatal("remote touched") })
			if got, readErr := os.ReadFile(path); err == nil || readErr != nil || string(got) != contents {
				t.Fatal("ambiguous profile accepted or changed")
			}
		})
	}
}

func TestRemovalRechecksRegistrationAfterStop(t *testing.T) {
	for _, setting := range []string{"FIXTURE_SETTING", "SAVECRAFT_FIXTURE_SETTING"} {
		t.Run(setting, func(t *testing.T) {
			cfg, paths := removalFixture(t)
			path := filepath.Join(paths.ConfigDir, "env")
			before := setupRegistration(t, path, setting)
			replacement := strings.Replace(before, "fixture-token", "another-token", 1)
			unit := unitFilePath(cfg)
			writeRemovalUnit(t, cfg)
			run := func(name string, args ...string) ([]byte, error) {
				checkUnitCommand(t, name, args, unit)
				if args[1] == "stop" {
					writeFixture(t, path+".new", replacement)
					if err := os.Rename(path+".new", path); err != nil {
						t.Fatal(err)
					}
				}
				return []byte("FragmentPath=" + unit + "\nActiveState=inactive\nDropInPaths=\n"), nil
			}
			err := fixtureUninstall(t, cfg, io.Discard, run, func(map[string]string) {
				t.Error("attempted deregistration with superseded credentials")
			})
			if !errors.Is(err, errTargetChanged) {
				t.Errorf("expected changed registration, got %v", err)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != replacement {
				t.Fatal("lost replacement profile")
			}
		})
	}
}
