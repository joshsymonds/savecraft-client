package svcmgr

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	"github.com/joshsymonds/savecraft-client/internal/signing"
)

func TestRemovalSignedCacheRoots(t *testing.T) {
	cfg, paths := removalFixture(t)
	override := filepath.Join(t.TempDir(), "plugins")
	t.Setenv("SAVECRAFT_CACHE_DIR", override)
	resolved, err := ResolveUninstallPaths(cfg.AppName)
	if err != nil {
		t.Fatal(err)
	}
	key, priv, err := signing.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("synthetic parser")
	defaultRoot := filepath.Join(paths.DataDir, "plugins")
	for _, root := range []string{defaultRoot, override} {
		if err := pluginmgr.NewCache(root).Write("game", "1.0", payload, signing.Sign(priv, payload)); err != nil {
			t.Fatal(err)
		}
	}
	custom := filepath.Join(override, "game", "parser.cache")
	before, err := os.ReadFile(custom)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := planRemovalWithKey(resolved, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(defaultRoot, "game", "parser.cache")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("signed default cache remains: %v", err)
	}
	if after, err := os.ReadFile(custom); err != nil || string(after) != string(before) {
		t.Errorf("signed override changed: %v", err)
	}
}

func TestRemovalInvalidVersionSkipsPayload(t *testing.T) {
	_, paths := removalFixture(t)
	game := filepath.Join(paths.DataDir, "plugins", "game")
	payload := filepath.Join(game, "parser.wasm")
	writeFixture(t, payload, "")
	if err := os.Truncate(payload, cleanupPayloadBytes); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(game, "version.txt"), "slot 1\n")
	writeFixture(t, filepath.Join(game, "sha256.txt"), strings.Repeat("0", 64))
	writeFixture(t, filepath.Join(game, "parser.wasm.sig"), strings.Repeat("s", 64))
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if _, err := unix.InotifyAddWatch(fd, payload, unix.IN_OPEN); err != nil {
		t.Fatal(err)
	}
	plan, err := planRemoval(paths)
	if err != nil || !plan.skippedCache {
		t.Fatalf("expected skipped flat set, plan=%v err=%v", plan, err)
	}
	var buf [unix.SizeofInotifyEvent]byte
	if _, err := unix.Read(fd, buf[:]); !errors.Is(err, unix.EAGAIN) {
		t.Fatalf("expected no parser open event, read error=%v", err)
	}
}

func TestRemovalUnusedCacheLink(t *testing.T) {
	cfg, paths := removalFixture(t)
	target := t.TempDir()
	sentinel := filepath.Join(target, "keep")
	writeFixture(t, sentinel, "sentinel")
	linkFixture(t, paths.CacheDir, target)
	if err := fixtureUninstall(t, cfg, io.Discard, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(paths.ConfigDir, "env")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("profile remains: %v", err)
	}
	if got, err := os.Readlink(paths.CacheDir); err != nil || got != target {
		t.Errorf("cache redirected or removed: %q %v", got, err)
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "sentinel" {
		t.Errorf("lost cache sentinel: %v", err)
	}
}

func TestRemovalManualWithoutSystemd(t *testing.T) {
	for _, tc := range []string{"absent", "system manager", "user manager", "daemon", "late unit"} {
		t.Run(tc, func(t *testing.T) {
			cfg, paths := installedRemovalFixture(t)
			t.Setenv("PATH", t.TempDir())
			runtimeDir := t.TempDir()
			t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
			system := removalSystem{
				noService: true,
				proc:      t.TempDir(),
				runDir:    t.TempDir(),
				run:       removalRunner(t.Context()),
			}
			switch tc {
			case "system manager":
				writeFixture(t, filepath.Join(system.runDir, "systemd/system", "fixture"), "")
			case "user manager":
				writeFixture(t, filepath.Join(runtimeDir, "systemd/private"), "")
			case "daemon":
				linkFixture(t, filepath.Join(system.proc, "123456789", "exe"), paths.Binary)
			}
			var finished bool
			err := uninstallPlatform(
				cfg,
				paths,
				io.Discard,
				system,
				func(plan *removalPlan, recheck func() error) error {
					finished = true
					if tc == "late unit" {
						writeRemovalUnit(t, cfg)
					}
					if err := recheck(); err != nil {
						return err
					}
					return plan.cleanup()
				},
			)
			ok := tc == "absent"
			if (err == nil) != ok || finished != (ok || tc == "late unit") {
				t.Fatalf("finished=%v err=%v", finished, err)
			}
			for _, path := range []string{paths.Binary, filepath.Join(paths.ConfigDir, "env")} {
				if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) != ok {
					t.Fatalf("unexpected state %s: %v", path, err)
				}
			}
		})
	}
}

func TestRemovalHardLinkedRegistration(t *testing.T) {
	for _, linkAt := range []string{"planning", "stop", "cleanup"} {
		t.Run(linkAt, func(t *testing.T) {
			cfg, paths := removalFixture(t)
			path := filepath.Join(paths.ConfigDir, "env")
			before := setupRegistration(t, path, "SAVECRAFT_FIXTURE_SETTING")
			other := filepath.Join(t.TempDir(), "env")
			link := func() {
				if err := os.Link(path, other); err != nil {
					t.Fatal(err)
				}
			}
			if linkAt == "planning" {
				link()
			}
			writeRemovalUnit(t, cfg)
			unit := unitFilePath(cfg)
			run := func(name string, args ...string) ([]byte, error) {
				checkUnitCommand(t, name, args, unit)
				if linkAt == "stop" && args[1] == "stop" {
					link()
				}
				return []byte("FragmentPath=" + unit + "\nActiveState=inactive\nDropInPaths=\n"), nil
			}
			var out strings.Builder
			err := fixtureUninstall(t, cfg, &out, run, func(map[string]string) {
				if linkAt != "cleanup" {
					t.Fatal("attempted deregistration of another profile")
				}
				link()
			})
			if linkAt == "planning" {
				if err != nil || !strings.Contains(out.String(), "Shared configuration") ||
					strings.Contains(out.String(), "fixture-token") {
					t.Fatalf("expected safe preservation warning: %v %s", err, out.String())
				}
			} else if !errors.Is(err, errTargetChanged) {
				t.Fatalf("ignored new link: %v", err)
			}
			for _, name := range []string{path, other} {
				if got, err := os.ReadFile(name); err != nil || string(got) != before {
					t.Fatalf("changed shared registration: %v", err)
				}
			}
		})
	}
}
