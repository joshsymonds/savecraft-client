package svcmgr

import (
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestSharedCommandReinstall(t *testing.T) {
	cfg, _ := removalFixture(t)
	home := os.Getenv("HOME")
	bin := filepath.Join(home, ".local/bin")
	command := filepath.Join(bin, cfg.Name)
	writeFixture(t, command, "first")
	writeFixture(t, filepath.Join(bin, "other"), "unrelated")
	unit := unitFilePath(cfg)
	// Migrate the previously generated read-only registration.
	paths := resolvePaths(cfg, home, command, nil)
	paths.bin = ""
	oldUnit := paths.render(cfg, command)
	writeFixture(t, unit, oldUnit)
	run := func(string, ...string) ([]byte, error) { return nil, nil }
	if err := install(cfg, command, run); err != nil {
		t.Fatal(err)
	}
	image, err := os.Readlink(command)
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]bool{
		"%h/.config/savecraft": true, "%h/.cache/savecraft": true,
		paths.plugins: true, filepath.Dir(image): true,
	}
	if filepath.Dir(image) == bin {
		t.Fatal("installed image still in shared directory")
	}
	// Retry an interruption after linking the command but before writing the unit.
	writeFixture(t, unit, oldUnit)
	writeFixture(t, image+".update.lock", "")
	// The CLI sees the resolved executable. The shell installer instead
	// renames a new download over the link when the release changes.
	if err := install(cfg, image, run); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(bin, ".download")
	writeFixture(t, fresh, "second")
	if err := os.Rename(fresh, command); err != nil {
		t.Fatal(err)
	}
	if err := install(cfg, command, run); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(unit)
	if err != nil {
		t.Fatal(err)
	}
	if got := writableOperands(string(content)); !maps.Equal(got, expected) {
		t.Fatalf("writable paths %v, want %v", got, expected)
	}
	if target, linkErr := os.Readlink(command); linkErr != nil || target != image {
		t.Fatalf("unexpected command target %q, %v", target, linkErr)
	}
	if data, readErr := os.ReadFile(image); readErr != nil || string(data) != "second" {
		t.Fatalf("service image not refreshed: %v", readErr)
	}
}

func TestSharedCommandRefusesOccupiedDestination(t *testing.T) {
	for _, kind := range []string{"redirect", "notes", "namesake"} {
		t.Run(kind, func(t *testing.T) {
			cfg, _ := removalFixture(t)
			command := filepath.Join(os.Getenv("HOME"), ".local/bin", cfg.Name)
			writeFixture(t, command, "installed")
			image := privateBinary(command)
			dir := filepath.Dir(image)
			sentinel := image
			switch kind {
			case "redirect":
				if err := os.Symlink(t.TempDir(), dir); err != nil {
					t.Fatal(err)
				}
			case "notes":
				sentinel = filepath.Join(dir, "notes")
			}
			writeFixture(t, sentinel, "personal")
			err := install(cfg, command, func(string, ...string) ([]byte, error) {
				t.Fatal("unexpected systemctl call")
				return nil, nil
			})
			if err == nil {
				t.Fatal("accepted occupied service directory")
			}
			for path, want := range map[string]string{command: "installed", sentinel: "personal"} {
				if got, readErr := os.ReadFile(path); readErr != nil || string(got) != want {
					t.Errorf("changed %s: %v", path, readErr)
				}
			}
		})
	}
}

func TestSharedCommandRemoval(t *testing.T) {
	const marker = "SAVECRAFT_TEST_SHARED_COMMAND"
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv(marker) == self {
		cfg, _ := removalFixtureAt(t, os.Getenv("HOME"))
		run := func(string, ...string) ([]byte, error) {
			return []byte("FragmentPath=" + unitFilePath(cfg) + "\nActiveState=inactive\nDropInPaths=\n"), nil
		}
		if err := fixtureUninstall(t, cfg, io.Discard, run, nil); err != nil {
			t.Fatal(err)
		}
		return
	}
	cfg, paths := installedRemovalFixture(t)
	other := filepath.Join(filepath.Dir(paths.Binary), "other")
	writeFixture(t, other, "unrelated")
	if err := install(cfg, paths.Binary, func(string, ...string) ([]byte, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
	image, err := os.Readlink(paths.Binary)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), paths.Binary, "-test.run=^TestSharedCommandRemoval$")
	cmd.Env = append(os.Environ(), marker+"="+image)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("uninstall: %v\n%s", runErr, out)
	}
	for _, path := range []string{image, paths.Binary, unitFilePath(cfg)} {
		if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
			t.Errorf("uninstall left %s: %v", path, statErr)
		}
	}
	if data, readErr := os.ReadFile(other); readErr != nil || string(data) != "unrelated" {
		t.Fatalf("changed unrelated file: %v", readErr)
	}
}
