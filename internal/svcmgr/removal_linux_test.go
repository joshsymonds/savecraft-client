package svcmgr

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	"github.com/joshsymonds/savecraft-client/internal/signing"
)

// Exercise service control in isolation, without planning file cleanup.
func removeLinuxService(cfg Config, run commandRunner, proc string, finish func() error) error {
	return removeService(cfg, removalSystem{run: run, proc: proc}, &removalPlan{}, finish)
}

func fixtureUninstall(t *testing.T, cfg Config, out io.Writer, run commandRunner, after func(map[string]string)) error {
	t.Helper()
	system := removalSystem{run: run, proc: t.TempDir()}
	if run == nil {
		system.run, system.noService = noUserUnit, true
	}
	return doUninstall(cfg, out, system, after)
}

func removalFixture(t *testing.T) (Config, UninstallPaths) {
	t.Helper()
	return removalFixtureAt(t, t.TempDir())
}

func removalFixtureAt(t *testing.T, home string) (Config, UninstallPaths) {
	t.Helper()
	t.Setenv("HOME", home)
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME"} {
		t.Setenv(key, "")
	}
	cfg := Config{
		Name:        "savecraft-daemon",
		AppName:     "savecraft",
		Description: "Syncs game saves to the cloud via Savecraft",
	}
	paths := UninstallPaths{
		ConfigDir: filepath.Join(home, ".config", "savecraft"),
		CacheDir:  filepath.Join(home, ".cache", "savecraft"),
		DataDir:   filepath.Join(home, ".local", "share", "savecraft"),
	}
	writeFixture(t, filepath.Join(paths.ConfigDir, "env"), "SAVECRAFT_AUTH_TOKEN=fixture\n")
	return cfg, paths
}

func writeFixture(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func writeRemovalUnit(t *testing.T, cfg Config) {
	t.Helper()
	binary := filepath.Join(os.Getenv("HOME"), ".local", "bin", cfg.Name)
	writeFixture(t, unitFilePath(cfg), UnitFileContent(cfg, binary))
}

func TestRemovalFailedStop(t *testing.T) {
	cfg, p := removalFixture(t)
	unit := unitFilePath(cfg)
	writeRemovalUnit(t, cfg)
	stop, disable := errors.New("stop failed"), errors.New("disable failed")
	err := fixtureUninstall(t, cfg, io.Discard, func(name string, args ...string) ([]byte, error) {
		checkUnitCommand(t, name, args, unit)
		switch args[1] {
		case "show":
			return []byte("FragmentPath=" + unit + "\nActiveState=active\nDropInPaths=\n"), nil
		case "stop":
			return nil, stop
		case "disable":
			return nil, disable
		}
		return nil, nil
	}, nil)
	if !errors.Is(err, stop) || !errors.Is(err, disable) {
		t.Errorf("missing stop or disable error: %v", err)
	}
	for _, path := range []string{unit, filepath.Join(p.ConfigDir, "env")} {
		if _, err := os.Stat(path); err != nil {
			t.Error(err)
		}
	}
}

func TestRemovalSentinels(t *testing.T) {
	cfg, p := removalFixture(t)
	override := filepath.Join(os.Getenv("HOME"), "shared", "plugins")
	t.Setenv("SAVECRAFT_CACHE_DIR", override)
	sentinels := []string{
		filepath.Join(filepath.Dir(override), "sibling"),
		filepath.Join(override, "keep"),
		filepath.Join(p.DataDir, "game.save"),
		filepath.Join(p.ConfigDir, "other"),
		filepath.Join(p.CacheDir, "keep"),
	}
	for _, path := range sentinels {
		writeFixture(t, path, "sentinel")
	}
	for range 2 {
		if err := fixtureUninstall(t, cfg, io.Discard, nil, nil); err != nil {
			t.Fatal(err)
		}
		for _, path := range sentinels {
			if data, err := os.ReadFile(path); err != nil || string(data) != "sentinel" {
				t.Errorf("lost sentinel %s", path)
			}
		}
		if _, err := os.Stat(filepath.Join(p.ConfigDir, "env")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("env remains: %v", err)
		}
	}
}

func TestRemovalRejectsAmbiguityBeforeEffects(t *testing.T) {
	cases := map[string]func(*testing.T, *UninstallPaths, Config){
		"relative XDG": func(t *testing.T, _ *UninstallPaths, _ Config) { t.Helper(); t.Setenv("XDG_CONFIG_HOME", "relative") },
		"invalid home": func(t *testing.T, _ *UninstallPaths, _ Config) { t.Helper(); t.Setenv("HOME", "/") },
		"unknown file": func(t *testing.T, p *UninstallPaths, _ Config) {
			t.Helper()
			writeFixture(t, filepath.Join(p.ConfigDir, "env"), "# unrelated")
		},
		"shared config": func(t *testing.T, p *UninstallPaths, _ Config) {
			t.Helper()
			writeFixture(t, filepath.Join(p.ConfigDir, "env"), "SAVECRAFT_AUTH_TOKEN=test\nGAME=also\n")
		},
		"unknown unit": func(t *testing.T, _ *UninstallPaths, cfg Config) {
			t.Helper()
			writeFixture(t, unitFilePath(cfg), "[Service]\nExecStart=/other")
		},
		"redirected parent": func(t *testing.T, p *UninstallPaths, _ Config) {
			t.Helper()
			linkFixture(t, filepath.Dir(filepath.Dir(p.DataDir)), t.TempDir())
		},
		"dangling link": func(t *testing.T, p *UninstallPaths, _ Config) {
			t.Helper()
			linkFixture(t, p.CacheDir, filepath.Join(t.TempDir(), "missing"))
		},
		"redirected plugin directory": func(t *testing.T, p *UninstallPaths, _ Config) {
			t.Helper()
			linkFixture(t, filepath.Join(p.DataDir, "plugins"), t.TempDir())
		},
		"unexpected plugin root type": func(t *testing.T, p *UninstallPaths, _ Config) {
			t.Helper()
			writeFixture(t, filepath.Join(p.DataDir, "plugins"), "sentinel")
		},
		"redirected unit": func(t *testing.T, _ *UninstallPaths, cfg Config) {
			t.Helper()
			if err := os.Remove(unitFilePath(cfg)); err != nil {
				t.Fatal(err)
			}
			linkFixture(t, unitFilePath(cfg), t.TempDir())
		},
		"modified unit": func(t *testing.T, _ *UninstallPaths, cfg Config) {
			t.Helper()
			content := UnitFileContent(cfg, filepath.Join(os.Getenv("HOME"), ".local", "bin", cfg.Name))
			writeFixture(t, unitFilePath(cfg), content+"Also=fixture.service\n")
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, p := removalFixture(t)
			writeRemovalUnit(t, cfg)
			setup(t, &p, cfg)
			err := fixtureUninstall(t,
				cfg,
				io.Discard,
				func(_ string, _ ...string) ([]byte, error) { t.Fatal("service touched"); return nil, nil },
				func(map[string]string) { t.Fatal("remote touched") },
			)
			if err == nil {
				t.Fatal("accepted ambiguous target")
			}
			if _, err := os.Stat(filepath.Join(p.ConfigDir, "env")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func linkFixture(t *testing.T, path, target string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func checkUnitCommand(t *testing.T, name string, args []string, unit string) {
	t.Helper()
	if name != "systemctl" || len(args) < 2 || args[0] != "--user" {
		t.Fatalf("wrong command %s %q", name, args)
	}
	switch args[1] {
	case "show":
		if len(args) >= 3 && args[len(args)-1] == filepath.Base(unit) {
			return
		}
	case "stop", "disable":
		if len(args) == 3 && args[2] == filepath.Base(unit) {
			return
		}
	case "daemon-reload":
		if len(args) == 2 {
			return
		}
	}
	t.Fatalf("unexpected systemctl invocation %q", args)
}

func TestRemovalSystemd(t *testing.T) {
	for _, tc := range []struct {
		name, fragment, state, fail string
		ok                          bool
	}{
		{"verified", "", "inactive", "", true},
		{"still running", "", "active", "", false},
		{"unreadable", "", "", "show", false},
		{"different unit", "other", "inactive", "", false},
		{"reload failed", "", "inactive", "daemon-reload", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, p := removalFixture(t)
			unit := unitFilePath(cfg)
			writeRemovalUnit(t, cfg)
			var disabled, stopped, reloaded bool
			remote := false
			err := fixtureUninstall(t, cfg, io.Discard, func(name string, args ...string) ([]byte, error) {
				checkUnitCommand(t, name, args, unit)
				if tc.fail == args[1] {
					return nil, os.ErrPermission
				}
				switch args[1] {
				case "disable":
					disabled = true
				case "stop":
					stopped = true
				case "daemon-reload":
					reloaded = true
				case "show":
					state := "active"
					if stopped {
						state = tc.state
					}
					return []byte(
						"FragmentPath=" + unit + tc.fragment + "\nActiveState=" + state + "\nDropInPaths=\n",
					), nil
				}
				return nil, nil
			}, func(vars map[string]string) {
				remote = true
				if vars["SAVECRAFT_AUTH_TOKEN"] != "fixture" {
					t.Error("missing credentials")
				}
				if !disabled || !stopped || reloaded {
					t.Error("expected stopped, disabled unit until profile cleanup")
				}
			})
			cleaned := tc.ok || tc.fail == "daemon-reload"
			if (err == nil) != tc.ok || remote != cleaned {
				t.Fatalf("err=%v, remote=%v", err, remote)
			}
			if tc.ok && (!disabled || !stopped || !reloaded) {
				t.Errorf("disabled=%v stopped=%v reloaded=%v", disabled, stopped, reloaded)
			}
			if _, err := os.Stat(filepath.Join(p.ConfigDir, "env")); errors.Is(err, os.ErrNotExist) != cleaned {
				t.Errorf("wrong local state: %v", err)
			}
		})
	}
}

func TestRemovalManualDaemon(t *testing.T) {
	cfg, paths := removalFixture(t)
	for _, image := range []string{"savecraft-daemon", "savecraft-daemon-linux-amd64", "savecraft-daemon-linux-arm64"} {
		proc := t.TempDir()
		linkFixture(t, filepath.Join(proc, "123456788", "exe"), filepath.Join(t.TempDir(), image))
		err := removeLinuxService(cfg, noUserUnit, proc, func() error {
			t.Errorf("entered deregistration and cleanup with %s running", image)
			return nil
		})
		if err == nil {
			t.Errorf("accepted external %s with same user and profile", image)
		}
	}
	if _, err := os.Stat(filepath.Join(paths.ConfigDir, "env")); err != nil {
		t.Fatal(err)
	}
	proc := t.TempDir()
	linkFixture(
		t,
		filepath.Join(proc, "123456789", "exe"),
		filepath.Join(os.Getenv("HOME"), ".local", "bin", "savecraft-daemon (deleted)"),
	)
	if err := removeLinuxService(cfg, noUserUnit, proc, func() error { return nil }); err == nil {
		t.Fatal("missed running daemon")
	}
	if err := checkProcesses(filepath.Join(proc, "unavailable"), cfg); err == nil {
		t.Fatal("missing process information accepted")
	}
}

func TestRemovalSignedPlugins(t *testing.T) {
	_, paths := removalFixture(t)
	key, priv, err := signing.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	plugins := filepath.Join(paths.DataDir, "plugins")
	cache := pluginmgr.NewCache(plugins)
	wasm := []byte("fixture")
	if err := cache.Write("verified", "1.0", wasm, signing.Sign(priv, wasm)); err != nil {
		t.Fatal(err)
	}
	if err := cache.Write("unsigned", "1.0", wasm, []byte("bad")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"verified/save", "partial/parser.wasm", "unrelated"} {
		writeFixture(t, filepath.Join(plugins, name), "keep")
	}
	p := new(removalPlan)
	if err := p.addPlugins(plugins, key); err != nil {
		t.Fatal(err)
	}
	if err := p.cleanup(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"verified/save", "partial/parser.wasm", "unrelated"} {
		if _, err := os.Stat(filepath.Join(plugins, name)); err != nil {
			t.Error(err)
		}
	}
	if _, _, _, err := cache.Read("unsigned"); err != nil {
		t.Errorf("unsigned cache changed: %v", err)
	}
	remaining, err := os.ReadDir(filepath.Join(plugins, "verified"))
	if err != nil || len(remaining) != 1 || remaining[0].Name() != "save" {
		t.Errorf("unexpected cache contents: %v, %v", remaining, err)
	}
}

func TestRemovalChangedTargets(t *testing.T) {
	_, paths := removalFixture(t)
	p, err := planRemoval(paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(paths.ConfigDir, paths.ConfigDir+".old"); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(paths.ConfigDir, "env"), "game save")
	if _, err := p.files[0].read(); err == nil {
		t.Error("read replacement file")
	}
	err = p.cleanup()
	var joined interface{ Unwrap() []error }
	if !errors.As(err, &joined) || len(joined.Unwrap()) != 2 {
		t.Fatalf("expected both cleanup errors: %v", err)
	}
	failures := map[string]bool{paths.ConfigDir: true, filepath.Join(paths.ConfigDir, "env"): true}
	for _, failure := range joined.Unwrap() {
		var pathErr *os.PathError
		if !errors.As(failure, &pathErr) || !errors.Is(pathErr, errTargetChanged) || !failures[pathErr.Path] {
			t.Fatalf("unexpected cleanup failure: %v", failure)
		}
		delete(failures, pathErr.Path)
	}
	if data, err := os.ReadFile(filepath.Join(paths.ConfigDir, "env")); err != nil || string(data) != "game save" {
		t.Fatal("replacement lost")
	}
}

func TestRemovalCoexistingPluginFormats(t *testing.T) {
	key, priv, err := signing.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("synthetic\nwasm")
	sig := signing.Sign(priv, payload)
	digest := fmt.Sprintf("%x", sha256.Sum256(payload))
	generation := func(version, hash string, signature []byte) string {
		header, err := json.Marshal(map[string]any{"version": version, "sha256": hash, "signature": signature})
		if err != nil {
			t.Fatal(err)
		}
		return string(header) + "\n" + string(payload)
	}
	valid := generation("1.0", digest, sig)
	withContract := func(contract string) string {
		return strings.Replace(valid, "{", `{"contract":`+contract+",", 1)
	}
	override := filepath.Join(t.TempDir(), "custom")
	t.Setenv("SAVECRAFT_CACHE_DIR", override)
	writeFixture(t, filepath.Join(override, "game", "parser.cache"), valid)
	for _, tc := range []struct {
		name, cache, flatHash   string
		removeCache, removeFlat bool
	}{
		{"both", valid, digest, true, true},
		{"default contract", withContract(`{}`), digest, true, true},
		{"file contract", withContract(`{"unit":"file"}`), digest, true, true},
		{"unknown unit", withContract(`{"unit":"future"}`), digest, false, true},
		{"unknown contract key", withContract(`{"unit":"directory","save":1}`), digest, false, true},
		{"duplicate contract key", withContract(`{"unit":"file","unit":"directory"}`), digest, false, true},
		{"invalid members", withContract(`{"members":"*.sav"}`), digest, false, true},
		{"invalid exclude dirs", withContract(`{"exclude_dirs":[1]}`), digest, false, true},
		{"null contract", withContract(`null`), digest, false, true},
		{"null member", withContract(`{"members":[null]}`), digest, false, true},
		{"corrupt-flat", valid, "bad", true, false},
		{"missing newline", "{}", digest, false, true},
		{"broken header", "bad\n" + string(payload), digest, false, true},
		{"bad hash", generation("1.0", strings.Repeat("0", 64), sig), digest, false, true},
		{"missing version", generation("  ", digest, sig), digest, false, true},
		{"uppercase digest", generation("1.0", strings.ToUpper(digest), sig), digest, false, true},
		{"duplicate key", strings.Replace(valid, "{", `{"version":"duplicate",`, 1), digest, false, true},
		{"unknown key", strings.Replace(valid, "{", `{"game":"save",`, 1), digest, false, true},
		{"wrong signature", generation("1.0", digest, signing.Sign(priv, []byte("other"))), digest, false, true},
		{"truncated", valid[:len(valid)-1], digest, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, paths := removalFixture(t)
			plugins := filepath.Join(paths.DataDir, "plugins")
			game := filepath.Join(plugins, tc.name)
			writeFixture(t, filepath.Join(game, "parser.cache"), tc.cache)
			writeFixture(t, filepath.Join(game, ".parser-partial"), valid)
			writeFixture(t, filepath.Join(game, "save"), "game")
			flat := map[string]string{
				"parser.wasm":     string(payload),
				"parser.wasm.sig": string(sig),
				"version.txt":     "1.0\n",
				"sha256.txt":      tc.flatHash + "\n",
			}
			for name, data := range flat {
				writeFixture(t, filepath.Join(game, name), data)
			}
			plan := new(removalPlan)
			if err := plan.addPlugins(plugins, key); err != nil {
				t.Fatal(err)
			}
			if err := plan.cleanup(); err != nil {
				t.Fatal(err)
			}
			check := func(name, content string, removed bool) {
				data, err := os.ReadFile(name)
				if removed && !errors.Is(err, os.ErrNotExist) || !removed && (err != nil || string(data) != content) {
					t.Errorf("unexpected state for %q, want removed=%v, err=%v", name, removed, err)
				}
			}
			check(filepath.Join(game, "parser.cache"), tc.cache, tc.removeCache)
			for name, data := range flat {
				check(filepath.Join(game, name), data, tc.removeFlat)
			}
			check(filepath.Join(game, "save"), "game", false)
			check(filepath.Join(game, ".parser-partial"), valid, false)
			check(filepath.Join(override, "game", "parser.cache"), valid, false)
		})
	}
}

func TestRemovalCacheBudgets(t *testing.T) {
	key, priv, err := signing.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	const bodyBudget = 32 // Exercise the same verification with a small payload.
	for _, tc := range []struct {
		name         string
		header, body int
		valid        bool
	}{
		{"both exact", 64 << 10, bodyBudget, true},
		{"header one over", 64<<10 + 1, bodyBudget - 1, false},
		{"payload one over", 64<<10 - 1, bodyBudget + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := []byte(strings.Repeat("p", tc.body))
			line, err := json.Marshal(
				pluginHeader{
					Version:   "v",
					SHA256:    fmt.Sprintf("%x", sha256.Sum256(payload)),
					Signature: signing.Sign(priv, payload),
					Contract:  pluginContract{Unit: "directory", Members: []string{"world.sav"}},
				},
			)
			if err != nil {
				t.Fatal(err)
			}
			header := string(line) + strings.Repeat(" ", tc.header-len(line)-1) + "\n"
			data := header + string(payload)
			reader := strings.NewReader(data + "unread")
			verified, err := verifyGeneration(reader, int64(len(data)), bodyBudget, key)
			if err != nil || verified != tc.valid {
				t.Fatalf("verified=%v err=%v", verified, err)
			}
			if tc.valid && reader.Len() != len("unread") {
				t.Error("read past planned size")
			}
			if !tc.valid && reader.Len() < len(data)+len("unread")-(64<<10) {
				t.Error("read beyond header budget")
			}
		})
	}
}

func TestRemovalCachePreservesAmbiguousEntries(t *testing.T) {
	cfg, paths := removalFixture(t)
	plugins := filepath.Join(paths.DataDir, "plugins")
	target := filepath.Join(t.TempDir(), "save")
	writeFixture(t, target, "sentinel")
	link := filepath.Join(plugins, "redirected", "parser.cache")
	linkFixture(t, link, target)
	for name, size := range map[string]int64{"parser.cache": (64 << 20) + (64 << 10) + 1, "parser.wasm": (64 << 20) + 1} {
		path := filepath.Join(plugins, "oversized", name)
		writeFixture(t, path, "")
		if err := os.Truncate(path, size); err != nil {
			t.Fatal(err)
		}
	}
	var output strings.Builder
	if err := fixtureUninstall(t, cfg, &output, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "preserved") {
		t.Fatal("silent skip")
	}
	for _, path := range []string{link, filepath.Join(plugins, "oversized", "parser.cache"), filepath.Join(plugins, "oversized", "parser.wasm")} {
		if _, err := os.Lstat(path); err != nil {
			t.Error(err)
		}
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "sentinel" {
		t.Fatal("changed link target")
	}
}

func TestRemovalShutdownWindow(t *testing.T) {
	cfg, _ := removalFixture(t)
	called := false
	err := fixtureUninstall(t, cfg, io.Discard, nil, func(map[string]string) {
		called = true
		_ = WithDaemonInstance(
			cfg.AppName,
			func() error { t.Error("entered daemon startup during deregistration"); return nil },
		)
	})
	if err != nil || !called {
		t.Fatalf("removal err=%v callback=%v", err, called)
	}
	if err := WithDaemonInstance(cfg.AppName, func() error {
		if err := fixtureUninstall(t,
			cfg,
			io.Discard,
			nil,
			func(map[string]string) { t.Error("deregistered active instance") },
		); err == nil {
			t.Error("accepted running daemon")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRemovalMetadata(t *testing.T) {
	for _, kind := range []string{"config", "unit"} {
		t.Run(kind, func(t *testing.T) {
			cfg, p := removalFixture(t)
			path := filepath.Join(p.ConfigDir, "env")
			if kind == "unit" {
				path = unitFilePath(cfg)
			}
			writeFixture(t, path, "OTHER=1\n")
			const size = 4 << 20
			if err := os.Truncate(path, size); err != nil {
				t.Fatal(err)
			}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			err := fixtureUninstall(t, cfg, io.Discard, func(string, ...string) ([]byte, error) {
				t.Fatal("service touched for oversized metadata")
				return nil, nil
			}, nil)
			runtime.ReadMemStats(&after)
			allocated := after.TotalAlloc - before.TotalAlloc
			t.Logf("%d bytes allocated rejecting %d bytes", allocated, size)
			if err == nil || errors.Is(err, ErrUnverifiedService) || allocated >= size {
				t.Errorf("expected bounded rejection, got %v", err)
			}
			if st, err := os.Stat(path); err != nil || st.Size() != size {
				t.Fatal("oversized metadata lost")
			}
		})
	}
}

func TestRemovalMountedConfig(t *testing.T) {
	const denied = "bind mount unavailable in user namespace"
	if os.Getenv("SAVECRAFT_TEST_MOUNT_NAMESPACE") == "" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestRemovalMountedConfig$", "-test.v")
		cmd.Env = append(os.Environ(), "SAVECRAFT_TEST_MOUNT_NAMESPACE=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWNS | unix.CLONE_NEWUSER,
			UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}}}
		out, err := cmd.CombinedOutput()
		if errors.Is(err, os.ErrPermission) {
			t.Skipf("mount namespace unavailable: %v", err)
		}
		if err != nil {
			t.Fatalf("mount fixture: %v\n%s", err, out)
		}
		if strings.Contains(string(out), denied) {
			t.Skip(denied)
		}
		return
	}
	cfg, p := removalFixture(t)
	other := t.TempDir()
	env := filepath.Join(other, "env")
	const content = "SAVECRAFT_SERVER_URL=https://127.0.0.1:1\n"
	writeFixture(t, env, content)
	if err := unix.Mount(other, p.ConfigDir, "", unix.MS_BIND, ""); err != nil {
		// A runner may allow CLONE_NEWUSER but deny the bind mount itself.
		if errors.Is(err, os.ErrPermission) {
			t.Skip(denied)
		}
		t.Fatal(err)
	}
	defer unix.Unmount(p.ConfigDir, 0)
	err := fixtureUninstall(
		t,
		cfg,
		io.Discard,
		nil,
		func(map[string]string) { t.Error("deregistered redirected config") },
	)
	if err == nil {
		t.Error("accepted mounted directory")
	}
	if data, err := os.ReadFile(env); err != nil || string(data) != content {
		t.Error("lost mounted env")
	}
}

func TestRemovalBinary(t *testing.T) {
	_, paths := removalFixture(t)
	paths.Binary = filepath.Join(os.Getenv("HOME"), ".local", "bin", "savecraft-daemon")
	writeFixture(t, paths.Binary, "save")
	if _, err := planRemoval(paths); err == nil {
		t.Error("accepted unrelated binary")
	}
	if err := os.Remove(paths.Binary); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(paths.Binary, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := planRemoval(paths); !errors.Is(err, errNonRegular) {
		t.Errorf("directory accepted: %v", err)
	}

	cfg, paths := installedRemovalFixture(t)
	system := removalSystem{run: noUserUnit, proc: t.TempDir(), noService: true}
	checkCleanupRetry(t, cfg, paths, system, []string{paths.Binary, filepath.Join(paths.ConfigDir, "env")})
}

func installedRemovalFixture(t *testing.T) (Config, UninstallPaths) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	link := func(home string) (Config, UninstallPaths, error) {
		cfg, paths := removalFixtureAt(t, home)
		paths.Binary = filepath.Join(home, ".local", "bin", cfg.Name)
		if err := os.MkdirAll(filepath.Dir(paths.Binary), 0700); err != nil {
			t.Fatal(err)
		}
		return cfg, paths, os.Link(exe, paths.Binary)
	}
	cfg, paths, err := link(t.TempDir())
	if errors.Is(err, unix.EXDEV) {
		// Keep the entire profile on the executable's mount. The real
		// removal guard rejects any mount crossing below HOME.
		//nolint:usetesting // t.TempDir is on the wrong filesystem.
		home, mkErr := os.MkdirTemp(filepath.Dir(exe), "removal-*")
		if mkErr != nil {
			t.Fatal(mkErr)
		}
		t.Cleanup(func() {
			if err := os.RemoveAll(home); err != nil {
				t.Error(err)
			}
		})
		cfg, paths, err = link(home)
	}
	if err != nil {
		t.Fatal(err)
	}
	return cfg, paths
}

func TestRemovalLastLookup(t *testing.T) {
	_, p := removalFixture(t)
	path := filepath.Join(p.ConfigDir, "env")
	original, err := inspectFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := openDirectory(p.ConfigDir)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDirectory(dir)
	// Replace after the parent and original name have been checked.
	writeFixture(t, path+".new", "restored save")
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	if err := original.removeVerified(dir, "env"); !errors.Is(err, errTargetChanged) {
		t.Errorf("late replacement: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "restored save" {
		t.Error("late replacement lost")
	}
}

func TestRemovalIndependentProfiles(t *testing.T) {
	cfg, _ := removalFixture(t)
	other := t.TempDir()
	ran := false
	err := WithDaemonInstance(cfg.AppName, func() error {
		t.Setenv("HOME", other)
		return fixtureUninstall(t, cfg, io.Discard, nil, func(map[string]string) { ran = true })
	})
	if err != nil || !ran {
		t.Fatalf("independent profile blocked: %v", err)
	}
}

func TestRemovalCancelledStop(t *testing.T) {
	cfg, p := removalFixture(t)
	unit := unitFilePath(cfg)
	writeRemovalUnit(t, cfg)
	// Use a private PATH and a synthetic stalled stop.
	bin := t.TempDir()
	script := filepath.Join(bin, "systemctl")
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	linkFixture(t, filepath.Join(bin, "sleep"), sleep)
	writeFixture(t, script, "#!/bin/sh\nexec sleep 10\n")
	if err := os.Chmod(script, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	disabled := errors.New("disable failed")
	err = fixtureUninstall(t, cfg, io.Discard, func(name string, args ...string) ([]byte, error) {
		checkUnitCommand(t, name, args, unit)
		switch args[1] {
		case "show":
			return []byte("FragmentPath=" + unit + "\nActiveState=active\nDropInPaths=\n"), nil
		case "disable":
			return nil, disabled
		case "stop":
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			return removalRunner(ctx)(name, args...)
		}
		t.Fatal("unexpected effect")
		return nil, nil
	}, func(map[string]string) { t.Fatal("deregistered without shutdown") })
	if !errors.Is(err, disabled) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lost failure: %v", err)
	}
	for _, path := range []string{unit, filepath.Join(p.ConfigDir, "env")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}

func noUserUnit(_ string, args ...string) ([]byte, error) {
	if args[1] != "show" {
		return nil, errors.New("unexpected manager effect")
	}
	return []byte("LoadState=not-found\nFragmentPath=\nActiveState=inactive\nDropInPaths=\n"), nil
}

func TestRemovalEquivalentRoots(t *testing.T) {
	cfg, paths := removalFixture(t)
	for key, path := range map[string]string{
		"XDG_CONFIG_HOME": paths.ConfigDir, "XDG_CACHE_HOME": paths.CacheDir, "XDG_DATA_HOME": paths.DataDir,
	} {
		t.Setenv(key, filepath.Dir(path)+"/./")
	}
	got, err := ResolveUninstallPaths(cfg.AppName)
	if err != nil || got != paths {
		t.Fatalf("changed targets: %+v, %v", got, err)
	}
	for _, unsafe := range []string{"//", "relative/", os.Getenv("HOME") + "/link/../"} {
		t.Setenv("XDG_CONFIG_HOME", unsafe)
		if _, err := ResolveUninstallPaths(cfg.AppName); err == nil {
			t.Errorf("accepted %s", unsafe)
		}
	}
}

func TestRemovalOtherFlavor(t *testing.T) {
	cfg, _ := removalFixture(t)
	for _, other := range []string{"savecraft-staging", "savecraft"} {
		called := false
		err := WithDaemonInstance(other, func() error {
			return removeLinuxService(cfg, noUserUnit, t.TempDir(), func() error {
				called = true
				if err := WithDaemonInstance(
					cfg.AppName,
					func() error { t.Error("same flavor started"); return nil },
				); err == nil {
					t.Error("missing removal guard")
				}
				return nil
			})
		})
		if err != nil || !called {
			t.Fatalf("other %s blocked removal of %s: %v", other, cfg.AppName, err)
		}
		cfg.AppName, cfg.Name = "savecraft-staging", "savecraft-staging-daemon"
	}
}

func TestRemovalMissingUnit(t *testing.T) {
	cfg, paths := removalFixture(t)
	for _, state := range []string{
		"LoadState=loaded\nFragmentPath=/custom/user/savecraft-daemon.service\nActiveState=inactive\nDropInPaths=\n",
		"",
		"LoadState=not-found\nFragmentPath=\nActiveState=active\nDropInPaths=\n",
	} {
		run := func(name string, args ...string) ([]byte, error) {
			checkUnitCommand(t, name, args, unitFilePath(cfg))
			if args[1] != "show" {
				t.Fatal("made changes to unknown service")
			}
			return []byte(state), nil
		}
		err := removeLinuxService(
			cfg,
			run,
			t.TempDir(),
			func() error { t.Error("cleanup despite unverified manager state"); return nil },
		)
		if err == nil {
			t.Errorf("accepted %q", state)
		}
	}
	if _, err := os.Stat(filepath.Join(paths.ConfigDir, "env")); err != nil {
		t.Fatal(err)
	}
}

func TestRemovalDeniedLegacyProcess(t *testing.T) {
	cfg, _ := removalFixture(t)
	proc := t.TempDir()
	pid := filepath.Join(proc, "123456789")
	linkFixture(t, filepath.Join(pid, "exe"), "/fixture/savecraft-daemon")
	writeFixture(
		t,
		filepath.Join(pid, "status"),
		fmt.Sprintf("Uid:\t%d\t%d\t%d\t%d\n", os.Getuid(), os.Getuid(), os.Getuid(), os.Getuid()),
	)
	if err := os.Chmod(pid, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(pid, 0700)
	if _, err := os.Readlink(filepath.Join(pid, "exe")); !errors.Is(err, os.ErrPermission) {
		t.Skip("requires non-privileged process")
	}
	if err := removeLinuxService(
		cfg,
		noUserUnit,
		proc,
		func() error { t.Error("entered cleanup"); return nil },
	); err == nil {
		t.Error("ignored permission failure")
	}
}

func TestRemovalRechecksSameProcessView(t *testing.T) {
	cfg, paths := removalFixture(t)
	system := removalSystem{proc: t.TempDir(), run: noUserUnit, noService: true}
	called := false
	err := doUninstall(cfg, io.Discard, system, func(map[string]string) {
		called = true
		linkFixture(t, filepath.Join(system.proc, "123456789", "exe"), "/fixture/savecraft-daemon")
	})
	if !called || err == nil {
		t.Fatalf("late start missed: %v, deregistered=%v", err, called)
	}
	if _, err := os.Stat(filepath.Join(paths.ConfigDir, "env")); err != nil {
		t.Fatal(err)
	}
}

func TestRemovalDeniedProcessIdentity(t *testing.T) {
	cfg, _ := removalFixture(t)
	status := filepath.Join(t.TempDir(), "status")
	for _, tc := range []struct {
		name      string
		uid       int
		unrelated bool
	}{
		{"savecraft-daemo", os.Getuid(), false}, // Linux truncates the release name.
		{"savecraftd", os.Getuid(), false},
		{"savecraft-daemo", os.Getuid() + 1, true},
		{"unrelated", os.Getuid(), true},
		{"", os.Getuid(), false},
	} {
		writeFixture(
			t,
			status,
			fmt.Sprintf("Name:\t%s\nUid:\t%d\t%d\t%d\t%d\n", tc.name, tc.uid, tc.uid, tc.uid, tc.uid),
		)
		if unrelatedProcess(status, cfg, "/tmp/fixture") != tc.unrelated {
			t.Errorf("wrong identity decision for %q uid %d", tc.name, tc.uid)
		}
	}
}

func TestRemovalHiddenUnit(t *testing.T) {
	cfg, paths := installedRemovalFixture(t)
	xdg := filepath.Join(os.Getenv("HOME"), "original")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("SAVECRAFT_CACHE_DIR", "")
	unit := unitFilePath(cfg)
	env := filepath.Join(xdg, cfg.AppName, "env")
	writeFixture(t, env, "SAVECRAFT_AUTH_TOKEN=original\n")
	// The original login manager searches the custom root directly.
	if err := install(cfg, paths.Binary, func(string, ...string) ([]byte, error) {
		return []byte(filepath.Dir(unit)), nil
	}); err != nil {
		t.Fatal(err)
	}
	linkFixture(t, wantsUnit(unit), unit)
	t.Setenv("XDG_CONFIG_HOME", "")
	stale := filepath.Join(paths.ConfigDir, "env")
	for _, hasStale := range []bool{true, false} {
		if !hasStale {
			if err := os.Remove(stale); err != nil {
				t.Fatal(err)
			}
		}
		system := removalSystem{run: noUserUnit, proc: t.TempDir()}
		err := uninstallPlatform(cfg, paths, io.Discard, system, func(plan *removalPlan, _ func() error) error {
			t.Error("entered deregistration with hidden unit")
			return plan.cleanup()
		})
		if err == nil {
			t.Fatal("new manager absence accepted as proof of no installation")
		}
		for _, path := range []string{paths.Binary, unit, wantsUnit(unit), env} {
			if _, err := os.Stat(path); err != nil {
				t.Error(err)
			}
		}
		if hasStale {
			if got, err := os.ReadFile(stale); err != nil || string(got) != "SAVECRAFT_AUTH_TOKEN=fixture\n" {
				t.Fatal("stale default profile changed")
			}
		}
	}
}

func TestRemovalReloadRetry(t *testing.T) {
	cfg, paths := installedRemovalFixture(t)
	unit := unitFilePath(cfg)
	writeRemovalUnit(t, cfg)
	reloads := 0
	run := func(name string, args ...string) ([]byte, error) {
		checkUnitCommand(t, name, args, unit)
		if _, err := os.Lstat(unit); errors.Is(err, os.ErrNotExist) {
			if args[1] != "daemon-reload" {
				return noUserUnit(name, args...)
			}
			reloads++
			if reloads == 1 {
				return nil, os.ErrPermission
			}
			return nil, nil
		}
		if args[1] == "daemon-reload" {
			t.Fatal("reloaded before withdrawing unit")
		}
		return []byte("FragmentPath=" + unit + "\nActiveState=inactive\nDropInPaths=\n"), nil
	}
	system := removalSystem{run: run, proc: t.TempDir()}
	remove := func() error {
		return uninstallPlatform(cfg, paths, io.Discard, system, func(plan *removalPlan, _ func() error) error {
			return plan.cleanup()
		})
	}
	if err := remove(); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("first removal: %v", err)
	}
	if _, err := os.Stat(filepath.Join(paths.ConfigDir, "env")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("profile cleanup did not finish: %v", err)
	}
	if _, err := os.Stat(paths.Binary); err != nil {
		t.Fatal(err)
	}
	if err := remove(); err != nil || reloads != 2 {
		t.Fatalf("retry: %v, reloads = %d", err, reloads)
	}
	for _, path := range []string{unit, paths.Binary} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("retry left %s: %v", path, err)
		}
	}
}

func TestRemovalServiceCleanupRetry(t *testing.T) {
	cfg, paths := installedRemovalFixture(t)
	unit := unitFilePath(cfg)
	writeFixture(t, unit, UnitFileContent(cfg, paths.Binary))
	env := filepath.Join(paths.ConfigDir, "env")
	run := func(name string, args ...string) ([]byte, error) {
		checkUnitCommand(t, name, args, unit)
		return []byte("FragmentPath=" + unit + "\nActiveState=inactive\nDropInPaths=\n"), nil
	}
	system := removalSystem{run: run, proc: t.TempDir()}
	checkCleanupRetry(t, cfg, paths, system, []string{paths.Binary, unit, env})
}

func checkCleanupRetry(t *testing.T, cfg Config, paths UninstallPaths, system removalSystem, targets []string) {
	t.Helper()
	for attempt := range 2 {
		err := uninstallPlatform(cfg, paths, io.Discard, system, func(plan *removalPlan, _ func() error) error {
			if attempt == 0 {
				writeFixture(t, filepath.Join(paths.ConfigDir, "env"), "SAVECRAFT_AUTH_TOKEN=changed\n")
			}
			return plan.cleanup()
		})
		if attempt == 0 && !errors.Is(err, errTargetChanged) || attempt == 1 && err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
		for _, path := range targets {
			_, err := os.Stat(path)
			if attempt == 0 && err != nil || attempt == 1 && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("attempt %d, %s: %v", attempt, path, err)
			}
		}
	}
}

func TestRemovalManualConflicts(t *testing.T) {
	for _, tc := range []struct {
		name, evidence string
	}{
		{"manager unavailable", ""},
		{"active", "ActiveState=active"},
		{"other fragment", "FragmentPath=/custom/user/savecraft-daemon.service"},
		{"overrides", "DropInPaths=/custom/override.conf"},
		{"loaded", "LoadState=loaded"},
		{"local service", ""},
		{"enabled link", ""},
		{"legacy unit", ""},
		{"unsafe profile", ""},
		{"running", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, paths := removalFixture(t)
			unit := unitFilePath(cfg)
			proc := t.TempDir()
			switch tc.name {
			case "local service":
				writeRemovalUnit(t, cfg)
			case "enabled link":
				linkFixture(t, wantsUnit(unit), unit)
			case "legacy unit":
				writeFixture(t, unit, "legacy")
				t.Setenv("XDG_CONFIG_HOME", filepath.Join(os.Getenv("HOME"), "new"))
			case "unsafe profile":
				linkFixture(t, paths.CacheDir, t.TempDir())
			case "running":
				linkFixture(t, filepath.Join(proc, "123456789", "exe"), "/fixture/savecraft-daemon")
			}
			run := func(name string, args ...string) ([]byte, error) {
				checkUnitCommand(t, name, args, unit)
				reply, err := noUserUnit(name, args...)
				if err != nil {
					t.Fatal(err)
				}
				if tc.name == "manager unavailable" {
					return nil, os.ErrPermission
				}
				// Contradictory properties must not be masked by the later not-found reply.
				return append([]byte(tc.evidence+"\n"), reply...), nil
			}
			system := removalSystem{proc: proc, run: run, noService: true}
			err := doUninstall(cfg, io.Discard, system, func(map[string]string) { t.Fatal("deregistered") })
			if _, statErr := os.Stat(filepath.Join(paths.ConfigDir, "env")); err == nil || statErr != nil {
				t.Fatalf("removal error %v, profile %v", err, statErr)
			}
		})
	}
}

func TestRemovalAlreadyClean(t *testing.T) {
	cfg, _ := removalFixture(t)
	if err := fixtureUninstall(t, cfg, io.Discard, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := fixtureUninstall(t, cfg, io.Discard, noUserUnit, nil); err != nil {
		t.Fatal(err)
	}
}

func TestRemovalManualRechecksService(t *testing.T) {
	cfg, paths := removalFixture(t)
	err := fixtureUninstall(t, cfg, io.Discard, nil, func(map[string]string) {
		writeFixture(t, unitFilePath(cfg), "new service")
	})
	if _, statErr := os.Stat(filepath.Join(paths.ConfigDir, "env")); err == nil || statErr != nil {
		t.Fatalf("late installation ignored: %v, profile %v", err, statErr)
	}
}
