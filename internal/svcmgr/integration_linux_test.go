package svcmgr

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Installer environment overrides need not survive into the uninstall shell.
func TestRemovalAfterServiceInstall(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		custom, xdg, modified, legacy bool
	}{
		{name: "default installer"},
		{name: "legacy", legacy: true},
		{name: "legacy with additional command", legacy: true, modified: true},
		{name: "custom cache", custom: true},
		{name: "custom XDG", xdg: true},
		{name: "custom XDG and cache", xdg: true, custom: true},
		{name: "additional command", modified: true},
		{name: "changed command", custom: true, modified: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := removalFixture(t)
			home := os.Getenv("HOME")
			if tc.xdg {
				home = filepath.Join(home, "Deck 100%")
				t.Setenv("HOME", home)
			}
			binary := filepath.Join(home, ".local", "bin", cfg.Name)
			if tc.xdg {
				t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "my config"))
			}
			unit := unitFilePath(cfg)
			t.Setenv("SAVECRAFT_STATUS_PORT", "9182")
			t.Setenv("SAVECRAFT_CACHE_DIR", "")
			if tc.custom {
				t.Setenv("SAVECRAFT_CACHE_DIR", filepath.Join(home, "parser \"cache\" 100%"))
			}
			calls := 0
			login := loginUnit(home, unit)
			run := func(_ string, args ...string) ([]byte, error) {
				calls++
				if len(args) > 2 && args[2] == "--property=UnitPath" {
					return []byte(filepath.Dir(login)), nil
				}
				return []byte("FragmentPath=" + unit + "\nActiveState=inactive\nDropInPaths=\n"), nil
			}
			if err := install(cfg, binary, run); err != nil {
				t.Fatal(err)
			}
			if tc.xdg {
				for _, path := range []string{login, wantsUnit(login)} {
					if target, err := os.Readlink(path); err != nil || target != unit {
						t.Fatalf("expected installed link %s to %s, got %s (%v)", path, unit, target, err)
					}
				}
			}
			t.Setenv("SAVECRAFT_STATUS_PORT", "")
			t.Setenv("SAVECRAFT_CACHE_DIR", "")
			if tc.legacy {
				writeFixture(t, unit, baselineUnit(cfg, binary))
			}
			if tc.modified {
				content, err := os.ReadFile(unit)
				if err != nil {
					t.Fatal(err)
				}
				altered := strings.Replace(string(content), " run\n", " other\n", 1)
				if !tc.custom {
					altered = strings.Replace(
						string(content),
						"ProtectSystem=strict",
						"ExecStop=/bin/false\nProtectSystem=strict",
						1,
					)
				}
				writeFixture(t, unit, altered)
			}
			calls = 0
			err := removeLinuxService(cfg, run, t.TempDir(), func() error { return nil })
			_, statErr := os.Stat(unit)
			switch {
			case tc.modified:
				if err == nil || calls != 0 || statErr != nil {
					t.Fatalf("modified service touched: %v, calls=%d, stat=%v", err, calls, statErr)
				}
			case err != nil || !errors.Is(statErr, os.ErrNotExist):
				t.Fatalf("uninstall: %v, stat=%v", err, statErr)
			case tc.xdg:
				for _, path := range []string{login, wantsUnit(login)} {
					if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("left login link %s: %v", path, err)
					}
				}
				if err := removeLinuxService(cfg, noUserUnit, t.TempDir(), func() error { return nil }); err != nil {
					t.Fatalf("repeat uninstall: %v", err)
				}
			}
		})
	}
}

// Literal output of the original user service renderer at 1c5f0a9.
func baselineUnit(cfg Config, binary string) string {
	return `[Unit]
Description=` + cfg.Description + `
After=network-online.target

[Service]
ExecStart=` + binary + ` run
Restart=always
RestartSec=5
EnvironmentFile=-%h/.config/savecraft/env

ProtectSystem=strict
ReadWritePaths=%h/.config/savecraft %h/.cache/savecraft ` + filepath.Dir(binary) + `

NoNewPrivileges=yes
PrivateTmp=yes

RestrictAddressFamilies=AF_INET AF_INET6

[Install]
WantedBy=default.target
`
}
