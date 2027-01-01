package svcmgr

import (
	"path/filepath"
	"runtime/debug"
	"testing"
)

func TestRemovalProcessScope(t *testing.T) {
	for _, name := range []string{"savecraftd.exe", "savecraft-tray.exe"} {
		install := t.TempDir()
		installed := filepath.Join(install, name)
		if !windowsComponent(name) || !windowsComponent(name+".NEXT.EXE") || windowsComponent(name+".previous") {
			t.Fatal("incorrect snapshot filter")
		}
		for _, tc := range []struct {
			image                 string
			mine, scoped, stopped bool
		}{
			{installed, true, true, false},
			{installed + ".next.exe", true, true, false},
			{installed + ".rollback.next.exe", true, true, false},
			{installed + ".rollback.next.exe", false, false, false},
			{installed + ".next.exe", false, false, false},
			{filepath.Join(t.TempDir(), name+".next.exe"), true, true, true},
			{filepath.Join(t.TempDir(), name), true, true, true},
			{filepath.Join(t.TempDir(), name), false, true, true},
			{installed, false, false, false},
			{"", false, false, false},
		} {
			for mode, want := range map[processCheck]bool{scopedDispatch: tc.scoped, verifyStopped: tc.stopped} {
				if err := checkImage(install, tc.image, tc.mine, mode); (err == nil) != want {
					t.Errorf("%s check=%d owner=%v err=%v", tc.image, mode, tc.mine, err)
				}
			}
		}
	}
}

func TestSetupImageScope(t *testing.T) {
	for _, tc := range []struct {
		command, app, flag string
		want               bool
	}{
		{"savecraftd", "savecraft", "main.appName=savecraft", true},
		{"savecraftd", "savecraft", "main.appName=savecraft-staging", false},
		{"savecraftd", "savecraft", "main.defaultStatusPort=9182", false},
		{"savecraft-tray", "savecraft", "main.defaultStatusPort=9182", true},
		{"savecraft-tray", "savecraft", "main.appName=savecraft -X main.defaultStatusPort=9183", false},
		{"savecraft-tray", "savecraft-staging", "main.appName=savecraft-staging -X main.defaultStatusPort=9182", false},
		{"savecraft-tray", "savecraft", "main.appName=savecraft -X main.defaultStatusPort=39182", true},
		{"savecraft-tray", "savecraft-staging", "main.defaultStatusPort=9183", true},
		{"savecraft-tray", "savecraft", "main.defaultStatusPort=9183", false},
		{"savecraft-tray", "savecraft", "main.appName=savecraft-staging -X main.defaultStatusPort=9182", false},
	} {
		info := &debug.BuildInfo{
			Path: "github.com/joshsymonds/savecraft-client/cmd/" + tc.command,
			Settings: []debug.BuildSetting{
				{Key: "GOOS", Value: "windows"},
				{Key: "GOARCH", Value: "amd64"},
				{Key: "-ldflags", Value: "-s -X " + tc.flag},
			},
		}
		if setupImage(info, tc.app, tc.command) != tc.want {
			t.Errorf("wrong setup decision for %+v", tc)
		}
		for i, other := range []string{"linux", "arm64"} {
			original := info.Settings[i].Value
			info.Settings[i].Value = other
			if setupImage(info, tc.app, tc.command) {
				t.Errorf("accepted %s as Windows x64", other)
			}
			info.Settings[i].Value = original
		}
		info.Path = "other/" + tc.command
		if setupImage(info, tc.app, tc.command) {
			t.Fatal("accepted unrelated application")
		}
	}
}

func TestComponentFloors(t *testing.T) {
	for _, tc := range []struct {
		incoming, daemon, tray, refresh string
		protected                       bool
	}{
		{"1.1.0", "1.1.5", "1.0.0", "RefreshTray", true},
		{"1.1.0", "1.0.0", "1.1.5", "RefreshDaemon", true},
		{"1.1.0", "1.2.0", "1.1.5", "", true},
		{"1.1.0", "1.1.0", "", "", false},
		{"1.1.0", "1.0.0", "1.1.0", "", false},
		{"0.0.99", "0.0.0-dev.100.a1b2c3d", "0.0.0-dev.99.abcdef1", "RefreshTray", true},
		{"0.0.99", "0.0.0-dev.98.a1b2c3d", "0.0.0-dev.100.abcdef1", "RefreshDaemon", true},
	} {
		var floors ImageFloors
		for command, flags := range map[string]string{
			"savecraftd":     "main.version=" + tc.daemon + " -X github.com/joshsymonds/savecraft-client/internal/svcmgr.msiLayout=fixture",
			"savecraft-tray": "main.releaseVersion=" + tc.tray,
		} {
			info := &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "-ldflags", Value: "-X " + flags}}}
			if err := floors.check(info, command, tc.incoming); err != nil {
				t.Fatal(err)
			}
		}
		if floors.Refresh() != tc.refresh || !floors.allows("ALL", "vpmus") ||
			floors.allows("ALL", "omus") == tc.protected || floors.allows("ALL", "amus") == tc.protected {
			t.Errorf("unsafe repair for %+v: %+v", tc, floors)
		}
		for _, feature := range []string{"RefreshDaemon", "RefreshTray"} {
			if floors.allows(feature, "omus") != (!tc.protected || feature == tc.refresh) {
				t.Errorf("wrong refresh %s for %+v", feature, tc)
			}
		}
	}
}

func TestMissingOnlyRepairFlags(t *testing.T) {
	for _, floors := range []ImageFloors{{Daemon: true}, {Tray: true}, {Daemon: true, Tray: true}} {
		for _, mode := range []string{"pmus", "pums", "sMuP", "vpmus", "umVsp"} {
			if !floors.allows("ALL", mode) {
				t.Errorf("%+v rejected missing-only mode %q", floors, mode)
			}
		}
		for _, mode := range []string{"", "mus", "pus", "pumsx", "ppums", "poums", "vpmusa", "pemus", "dpmus", "pcmus"} {
			if floors.allows("ALL", mode) {
				t.Errorf("%+v accepted unexpected mode %q", floors, mode)
			}
		}
	}
}

func TestHistoricalDaemonRequiresForwardUpgrade(t *testing.T) {
	info := &debug.BuildInfo{
		Settings: []debug.BuildSetting{{Key: "-ldflags", Value: "-X main.version=2.5.4 -X main.appName=savecraft"}},
	}
	var floors ImageFloors
	if err := floors.check(info, "savecraftd", "2.5.3"); err == nil || floors.Refresh() != "" {
		t.Fatal("older installer could retain incompatible setup and overwrite historical tray")
	}
	if err := floors.check(info, "savecraftd", "2.5.5"); err != nil {
		t.Fatal(err)
	}
	info.Settings[0].Value = "-X main.releaseVersion=dev"
	if err := floors.check(info, "savecraft-tray", ""); err != nil {
		t.Fatalf("removal needs no version floor: %v", err)
	}
}
