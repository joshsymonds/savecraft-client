package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

func TestLegacyTrayScope(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "Alice", "Savecraft", "savecraft-tray.exe")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, data, 0700); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(root, "other.exe")
	if err := os.WriteFile(unrelated, []byte("unrelated fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, image                  string
		holdsMutex, block, uncertain bool
	}{
		{"surviving predecessor", target, true, true, false},
		{"case variation", strings.ToUpper(target), true, true, false},
		{"unreadable holder", filepath.Join(root, "missing", "savecraft-tray.exe"), true, false, true},
		{"unrelated holder", unrelated, true, false, false},
		{"outside namesake without mutex", filepath.Join(root, "other", "savecraft-tray.exe"), false, false, false},
		{"unknown image", "", true, false, true},
		{"current tray with foreign mutex", target, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := tc.image
			got, inspectErr := legacyTrayConflict(target, image, func() (bool, error) { return tc.holdsMutex, nil })
			if (inspectErr != nil) != tc.uncertain {
				t.Fatalf("unexpected inspection result %v", inspectErr)
			}
			if got != tc.block {
				t.Fatalf("blocked = %t, want %t", got, tc.block)
			}
		})
	}
}

// Treat this test executable as the older copy. The installation path
// and basename have both changed, but the Go command identity has not.
func TestRenamedLegacyTray(t *testing.T) {
	earlier, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "savecraft-tray.exe")
	held, err := legacyTrayConflict(target, earlier, func() (bool, error) { return true, nil })
	if !held || err != nil {
		t.Fatalf("missed renamed supervisor holding the legacy mutex: %v", err)
	}
	held, err = legacyTrayConflict(target, earlier, func() (bool, error) { return false, nil })
	if held || err != nil {
		t.Fatalf("counted a copy without the mutex: %v", err)
	}
}

func TestLegacyTrayReleaseFlags(t *testing.T) {
	for flags, want := range map[string]string{
		"-X main.appName=savecraft -X main.defaultStatusPort=39182":        "savecraft",
		"-X main.appName=savecraft-staging -X main.defaultStatusPort=9183": "savecraft-staging",
		"-X main.defaultStatusPort=9183":                                   "savecraft-staging",
		"-X main.defaultStatusPort=9182":                                   "savecraft",
		"-X=main.appName=savecraft-staging":                                "savecraft-staging",
		"-X main.defaultStatusPort=9999":                                   "",
		"-X main.appName=savecraft -X main.defaultStatusPort=9183":         "",
		"-X main.appName=savecraft -X main.appName=savecraft-staging":      "",
	} {
		info := &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "-ldflags", Value: flags}}}
		if got := svcmgr.TrayFlavor(info); got != want {
			t.Errorf("%q: got %q, want %q", flags, got, want)
		}
	}
}

func TestLegacyTrayFiltersBeforeHandleScan(t *testing.T) {
	other := filepath.Join(t.TempDir(), "other.exe")
	if err := os.WriteFile(other, []byte("unrelated fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := legacyTrayConflict("savecraft-tray.exe", other, func() (bool, error) {
		t.Fatal("scanned handles of unrelated image")
		return false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestLegacyTrayInspectionFailure(t *testing.T) {
	image, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{image, filepath.Join(t.TempDir(), "savecraft-tray.exe")} {
		held, probeErr := legacyTrayConflict(image, path, func() (bool, error) { return false, os.ErrPermission })
		if held || !errors.Is(probeErr, os.ErrPermission) {
			t.Fatalf("inspection failure lost: %t, %v", held, probeErr)
		}
	}
}

func TestLegacyBuildScope(t *testing.T) {
	self, ok := debug.ReadBuildInfo()
	if !ok {
		t.Fatal("missing build info")
	}
	for _, tc := range []struct {
		name, path, flags                  string
		wantProbe, wantConflict, wantError bool
	}{
		{"production", self.Path, "-X main.defaultStatusPort=9182", true, true, false},
		{"staging", self.Path, "-X main.defaultStatusPort=9183", false, false, false},
		{"different command", "other", "-X main.defaultStatusPort=9182", false, false, false},
		{"ambiguous", self.Path, "-X main.defaultStatusPort=9999", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := &debug.BuildInfo{Path: tc.path, Settings: []debug.BuildSetting{{Key: "-ldflags", Value: tc.flags}}}
			probed := false
			held, err := legacyBuildConflict(info, func() (bool, error) {
				probed = true
				return true, nil
			})
			if probed != tc.wantProbe || held != tc.wantConflict || (err != nil) != tc.wantError {
				t.Fatalf("probed=%t held=%t err=%v", probed, held, err)
			}
		})
	}
}
