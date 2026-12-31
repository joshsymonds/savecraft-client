//go:build !darwin && !windows

package svcmgr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func clearServiceEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("SAVECRAFT_CACHE_DIR", "")
}

func TestUnitFileContent_SecurityDirectives(t *testing.T) {
	clearServiceEnvironment(t)
	cfg := Config{
		Name:        "savecraft-daemon",
		DisplayName: "Savecraft Daemon",
		Description: "Syncs game saves to the cloud via Savecraft",
		AppName:     "savecraft",
	}
	content := UnitFileContent(cfg, "/home/user/.local/bin/savecraftd")

	requiredLines := []string{
		"[Unit]",
		"Description=Syncs game saves to the cloud via Savecraft",
		"After=network-online.target",
		"[Service]",
		"ExecStart=/home/user/.local/bin/savecraftd run",
		"Restart=always",
		"RestartSec=5",
		"EnvironmentFile=-%h/.config/savecraft/env",
		"ProtectSystem=strict",
		"ProtectHome=read-only",
		"ReadWritePaths=%h/.config/savecraft %h/.cache/savecraft /home/user/.local/bin",
		"NoNewPrivileges=yes",
		"PrivateTmp=yes",
		"RestrictAddressFamilies=AF_INET AF_INET6",
		"[Install]",
		"WantedBy=default.target",
	}

	for _, line := range requiredLines {
		if !strings.Contains(content, line) {
			t.Errorf("unit file missing line: %q\n\nFull content:\n%s", line, content)
		}
	}
}

func TestUnitFileContent_ExecStartUsesRunSubcommand(t *testing.T) {
	cfg := Config{
		Name:    "test-daemon",
		AppName: "test",
	}
	content := UnitFileContent(cfg, "/usr/local/bin/testd")

	if !strings.Contains(content, "ExecStart=/usr/local/bin/testd run") {
		t.Errorf("ExecStart should include 'run' subcommand\n\nFull content:\n%s", content)
	}
}

func TestUnitFilePath(t *testing.T) {
	clearServiceEnvironment(t)
	cfg := Config{Name: "savecraft-daemon"}
	path := unitFilePath(cfg)

	if !strings.HasSuffix(path, ".config/systemd/user/savecraft-daemon.service") {
		t.Errorf("unexpected unit file path: %s", path)
	}
}

func TestInstall_WritesUnitAndCallsSystemctl(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	clearServiceEnvironment(t)

	var commands []string
	fakeRunner := func(name string, args ...string) ([]byte, error) {
		commands = append(commands, name+" "+strings.Join(args, " "))

		return nil, nil
	}

	cfg := Config{
		Name:        "test-daemon",
		DisplayName: "Test Daemon",
		Description: "A test service",
		AppName:     "test",
	}

	err := install(cfg, "/usr/bin/testd", fakeRunner)
	if err != nil {
		t.Fatalf("install: %v", err)
	}

	// Verify unit file was written.
	unitPath := filepath.Join(home, ".config", "systemd", "user", "test-daemon.service")

	content, readErr := os.ReadFile(unitPath)
	if readErr != nil {
		t.Fatalf("read unit file: %v", readErr)
	}

	if !strings.Contains(string(content), "ExecStart=/usr/bin/testd run") {
		t.Error("unit file missing ExecStart")
	}

	if !strings.Contains(string(content), "ProtectSystem=strict") {
		t.Error("unit file missing ProtectSystem")
	}

	// Verify systemctl commands.
	if len(commands) != 2 {
		t.Fatalf("expected 2 systemctl calls, got %d: %v", len(commands), commands)
	}

	if commands[0] != "systemctl --user daemon-reload" {
		t.Errorf("first command = %q, want systemctl --user daemon-reload", commands[0])
	}

	if commands[1] != "systemctl --user enable test-daemon.service" {
		t.Errorf("second command = %q, want systemctl --user enable test-daemon.service", commands[1])
	}
}

func TestServiceStart_CallsSystemctl(t *testing.T) {
	var commands []string
	fakeRunner := func(name string, args ...string) ([]byte, error) {
		commands = append(commands, name+" "+strings.Join(args, " "))

		return nil, nil
	}

	cfg := Config{Name: "test-daemon"}

	err := serviceStart(cfg, fakeRunner)
	if err != nil {
		t.Fatalf("serviceStart: %v", err)
	}

	if len(commands) != 1 || commands[0] != "systemctl --user start test-daemon.service" {
		t.Errorf("commands = %v", commands)
	}
}

func TestServiceStop_CallsSystemctl(t *testing.T) {
	var commands []string
	fakeRunner := func(name string, args ...string) ([]byte, error) {
		commands = append(commands, name+" "+strings.Join(args, " "))

		return nil, nil
	}

	cfg := Config{Name: "test-daemon"}

	err := serviceStop(cfg, fakeRunner)
	if err != nil {
		t.Fatalf("serviceStop: %v", err)
	}

	if len(commands) != 1 || commands[0] != "systemctl --user stop test-daemon.service" {
		t.Errorf("commands = %v", commands)
	}
}

func TestSystemctlRun_ErrorIncludesOutput(t *testing.T) {
	fakeRunner := func(_ string, _ ...string) ([]byte, error) {
		return []byte("unit not found"), os.ErrNotExist
	}

	err := systemctlRun(fakeRunner, "start", "bogus.service")
	if err == nil {
		t.Fatal("expected error")
	}

	if !strings.Contains(err.Error(), "unit not found") {
		t.Errorf("error should contain command output: %v", err)
	}

	if !strings.Contains(err.Error(), "systemctl start bogus.service") {
		t.Errorf("error should contain command args: %v", err)
	}
}

func TestControl_Restart(t *testing.T) {
	var called bool
	fake := func(name string, args ...string) ([]byte, error) {
		called = true
		if name != "systemctl" {
			t.Errorf("name = %q, want systemctl", name)
		}
		// Expect: systemctl --user restart test-daemon.service
		wantArgs := []string{"--user", "restart", "test-daemon.service"}
		for i, want := range wantArgs {
			if i >= len(args) || args[i] != want {
				t.Errorf("args[%d] = %q, want %q", i, args[i], want)
			}
		}

		return nil, nil
	}

	cfg := Config{Name: "test-daemon"}
	if err := control(cfg, "restart", fake); err != nil {
		t.Fatalf("control restart: %v", err)
	}
	if !called {
		t.Fatal("command runner was not called")
	}
}

func TestMigrateLoginUnit(t *testing.T) {
	clearServiceEnvironment(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := Config{Name: "testd", AppName: "test"}
	run := func(string, ...string) ([]byte, error) { return nil, nil }
	old := unitFilePath(cfg)
	if err := install(cfg, home+"/.local/bin/testd", run); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", home+"/new config")
	unit := unitFilePath(cfg)
	wants := filepath.Dir(old) + "/default.target.wants/testd.service"
	for range 2 {
		if err := install(cfg, home+"/.local/bin/testd", run); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{old, wants} {
			if target, err := filepath.EvalSymlinks(path); err != nil || target != unit {
				t.Fatalf("%s resolves to %q (%v)", path, target, err)
			}
		}
	}
	// The next manager searches only the new root. Reinstall must
	// retire both previous links before a later uninstall or login.
	run = func(_ string, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "--property=UnitPath") {
			return []byte(filepath.Dir(unit)), nil
		}
		return []byte("FragmentPath=" + unit + "\nActiveState=inactive\nDropInPaths=\n"), nil
	}
	if err := install(cfg, home+"/.local/bin/testd", run); err != nil {
		t.Fatal(err)
	}
	if err := removeLinuxService(cfg, run, t.TempDir(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{unit, old, wants} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("left unit %s", path)
		}
	}
}

func TestRedirectedServicePaths(t *testing.T) {
	for _, path := range []string{".cache/test", ".local/share/test/plugins", "custom", "custom/updates", "bin"} {
		t.Run(path, func(t *testing.T) {
			clearServiceEnvironment(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			if strings.HasPrefix(path, "custom") {
				t.Setenv("SAVECRAFT_CACHE_DIR", home+"/custom")
			}
			link := filepath.Join(home, path)
			if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(home, link); err != nil {
				t.Fatal(err)
			}
			if err := install(
				Config{Name: "testd", AppName: "test"},
				home+"/bin/testd",
				func(string, ...string) ([]byte, error) { return nil, nil },
			); err == nil {
				t.Fatal("allowed redirect")
			}
			if _, err := os.Stat(home + "/updates"); !os.IsNotExist(err) {
				t.Error("created updates outside cache")
			}
		})
	}
}

func TestServiceCacheChoice(t *testing.T) {
	clearServiceEnvironment(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home+"/xdg")
	t.Setenv("SAVECRAFT_CACHE_DIR", home+"/ambient")
	cfg := Config{Name: "testd", AppName: "test"}
	run := func(string, ...string) ([]byte, error) { return nil, nil }
	env := home + "/xdg/test/env"
	if err := os.MkdirAll(filepath.Dir(env), 0700); err != nil {
		t.Fatal(err)
	}
	for _, choice := range []struct{ value, want string }{
		{`"` + home + `/chosen cache"`, home + "/chosen cache"},
		{"", home + "/.local/share/test/plugins"},
	} {
		if err := os.WriteFile(env, []byte("SAVECRAFT_CACHE_DIR="+choice.value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := install(cfg, home+"/bin/testd", run); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(choice.want + "/updates"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(home + "/ambient"); !os.IsNotExist(err) {
			t.Error("created shadowed cache")
		}
	}
}

func TestInstallPreservesCustomizedUnit(t *testing.T) {
	for _, tc := range []struct {
		name                string
		xdg, legacy, retire bool
	}{
		{name: "default"},
		{name: "migration", xdg: true},
		{name: "retirement", xdg: true, legacy: true, retire: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearServiceEnvironment(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			cfg := Config{Name: "testd", AppName: "savecraft"}
			exe := home + "/my bin/testd"
			login := unitFilePath(cfg)
			content := UnitFileContent(cfg, exe)
			if tc.legacy {
				content = baselineUnit(cfg, exe)
			}
			content = strings.Replace(content, "Restart=always", "ExecStop=/bin/false\nRestart=always", 1)
			writeFixture(t, login, content)
			wants := wantsUnit(login)
			linkFixture(t, wants, login)
			if tc.xdg {
				t.Setenv("XDG_CONFIG_HOME", home+"/new")
			}
			unit := unitFilePath(cfg)
			calls := 0
			err := install(cfg, exe, func(string, ...string) ([]byte, error) {
				calls++
				if tc.retire {
					return []byte(filepath.Dir(unit)), nil
				}
				return nil, nil
			})
			if err == nil || calls != 0 {
				t.Errorf("expected refusal before systemctl, got %v and %d calls", err, calls)
			}
			if got, readErr := os.ReadFile(login); readErr != nil || string(got) != content {
				t.Errorf("customized unit changed or missing: %v", readErr)
			}
			if target, linkErr := os.Readlink(wants); linkErr != nil || target != login {
				t.Errorf("enablement changed to %q: %v", target, linkErr)
			}
			if tc.xdg {
				if _, statErr := os.Lstat(unit); !os.IsNotExist(statErr) {
					t.Errorf("unexpected publication: %v", statErr)
				}
			}
		})
	}
}

func TestInstallMigratesLegacyUnit(t *testing.T) {
	clearServiceEnvironment(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := Config{Name: "testd", AppName: "savecraft"}
	exe := home + "/bin/testd"
	login := unitFilePath(cfg)
	writeFixture(t, login, baselineUnit(cfg, exe))
	linkFixture(t, wantsUnit(login), login)
	t.Setenv("XDG_CONFIG_HOME", home+"/new")
	if err := install(cfg, exe, func(string, ...string) ([]byte, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{login, wantsUnit(login)} {
		if target, err := os.Readlink(path); err != nil || target != unitFilePath(cfg) {
			t.Errorf("unexpected link %s -> %q: %v", path, target, err)
		}
	}
}
