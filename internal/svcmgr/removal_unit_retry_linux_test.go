package svcmgr

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestRemovalBinaryFailureRetry(t *testing.T) {
	cfg, paths := installedRemovalFixture(t)
	unit := unitFilePath(cfg)
	writeRemovalUnit(t, cfg)
	reloaded := false
	run := func(name string, args ...string) ([]byte, error) {
		checkUnitCommand(t, name, args, unit)
		if args[1] == "daemon-reload" {
			_, err := os.Lstat(unit)
			reloaded = reloaded || errors.Is(err, os.ErrNotExist)
		}
		return []byte("FragmentPath=" + unit + "\nActiveState=inactive\nDropInPaths=\n"), nil
	}
	system := removalSystem{run: run, proc: t.TempDir()}
	remove := func() error {
		return uninstallPlatform(cfg, paths, io.Discard, system, func(plan *removalPlan, _ func() error) error {
			return plan.cleanup()
		})
	}
	bin := filepath.Dir(paths.Binary)
	if err := os.Chmod(bin, 0500); err != nil {
		t.Fatal(err)
	}
	err := remove()
	if chmodErr := os.Chmod(bin, 0700); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	if err == nil && os.Geteuid() == 0 {
		t.Skip("requires directory permissions to be enforced")
	}
	if !errors.Is(err, os.ErrPermission) || !reloaded {
		t.Fatalf("expected binary removal failure after reload: %v, reloaded=%v", err, reloaded)
	}
	if _, err := os.Lstat(filepath.Join(paths.ConfigDir, "env")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("profile remains: %v", err)
	}
	for _, path := range []string{unit, paths.Binary} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := remove(); err != nil {
		t.Fatalf("ordinary retry: %v", err)
	}
	for _, path := range []string{unit, paths.Binary} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("retry left %s: %v", path, err)
		}
	}
}

func TestRemovalSingleDropIn(t *testing.T) {
	cfg, paths := removalFixture(t)
	unit := unitFilePath(cfg)
	writeRemovalUnit(t, cfg)
	run := func(name string, args ...string) ([]byte, error) {
		checkUnitCommand(t, name, args, unit)
		if args[1] != "show" {
			t.Fatalf("modified service touched: %v", args)
		}
		return []byte("LoadState=loaded\nFragmentPath=" + unit +
			"\nActiveState=inactive\nDropInPaths=/custom/override.conf\n"), nil
	}
	err := fixtureUninstall(t, cfg, io.Discard, run, func(map[string]string) { t.Fatal("deregistered") })
	if err == nil {
		t.Fatal("accepted override")
	}
	for _, path := range []string{unit, filepath.Join(paths.ConfigDir, "env")} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRemovalMigratedLoginFragment(t *testing.T) {
	cfg, paths := removalFixture(t)
	home := os.Getenv("HOME")
	binary := filepath.Join(home, ".local", "bin", cfg.Name)
	login := unitFilePath(cfg)
	cache := filepath.Join(home, "Parser Cache")
	env := "SAVECRAFT_CACHE_DIR=\"" + cache + "\"\nSAVECRAFT_AUTH_TOKEN=fixture\n"
	writeFixture(t, filepath.Join(paths.ConfigDir, "env"), env)
	t.Setenv("SAVECRAFT_CACHE_DIR", cache)
	installRun := func(string, ...string) ([]byte, error) {
		return []byte(filepath.Dir(login)), nil
	}
	if err := install(cfg, binary, installRun); err != nil {
		t.Fatal(err)
	}
	xdg := filepath.Join(home, "new profile")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	unit := unitFilePath(cfg)
	writeFixture(t, filepath.Join(xdg, cfg.AppName, "env"), env)
	if err := install(cfg, binary, installRun); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SAVECRAFT_CACHE_DIR", "")
	var stopped, disabled, called bool
	run := func(name string, args ...string) ([]byte, error) {
		checkUnitCommand(t, name, args, unit)
		switch args[1] {
		case "disable":
			disabled = true
		case "stop":
			stopped = true
		case "show":
			state := "active"
			if stopped {
				state = "inactive"
			}
			return []byte(
				"LoadState=loaded\nFragmentPath=" + login + "\nActiveState=" + state + "\nDropInPaths=\n",
			), nil
		}
		return nil, nil
	}
	err := fixtureUninstall(t, cfg, io.Discard, run, func(vars map[string]string) {
		called = true
		if !stopped || !disabled || vars[removalAuthKey] != "fixture" {
			t.Fatal("wrong profile or premature deregistration")
		}
	})
	if err != nil || !called {
		t.Fatalf("uninstall: %v, callback=%v", err, called)
	}
	for _, path := range []string{unit, login, wantsUnit(login), filepath.Join(xdg, cfg.AppName, "env")} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("left %s: %v", path, err)
		}
	}
}

func TestRemovalRefusesUnverifiedLoginFragment(t *testing.T) {
	for _, kind := range []string{"missing", "copy", "indirect", "wrong target", "other alias"} {
		t.Run(kind, func(t *testing.T) {
			cfg, _ := removalFixture(t)
			home := os.Getenv("HOME")
			login := unitFilePath(cfg)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "new"))
			unit := unitFilePath(cfg)
			writeRemovalUnit(t, cfg)
			fragment := login
			switch kind {
			case "copy":
				writeFixture(t, login, UnitFileContent(cfg, filepath.Join(home, ".local", "bin", cfg.Name)))
			case "indirect":
				linkFixture(t, login, login+".other")
				linkFixture(t, login+".other", unit)
			case "wrong target":
				linkFixture(t, login, unit+".other")
			case "other alias":
				fragment = filepath.Join(home, "alias")
				linkFixture(t, fragment, unit)
			}
			run := func(name string, args ...string) ([]byte, error) {
				checkUnitCommand(t, name, args, unit)
				if args[1] != "show" {
					t.Fatalf("unverified service touched: %v", args)
				}
				return []byte(
					"LoadState=loaded\nFragmentPath=" + fragment + "\nActiveState=inactive\nDropInPaths=\n",
				), nil
			}
			if err := fixtureUninstall(t, cfg, io.Discard, run, nil); err == nil {
				t.Fatal("accepted unverified login fragment")
			}
		})
	}
}
