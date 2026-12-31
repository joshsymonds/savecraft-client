package main

import (
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestLaunchPermit(t *testing.T) {
	id := "Savecraft_Test_" + rand.Text()
	permit, err := windows.CreateEvent(nil, 0, 1, windows.StringToUTF16Ptr(id+"_permit"))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(permit)
	if err := startSetup(exec.CommandContext(t.Context(), filepath.Join(t.TempDir(), "missing.exe")), id); err == nil {
		t.Fatal("missing image started")
	}
	// Use the test executable with no tests, never the installed daemon.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^$")
	if err := startSetup(cmd, id); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	late := exec.CommandContext(t.Context(), exe, "-test.run=^$")
	if err := startSetup(late, id); err == nil {
		_ = late.Wait()
		t.Fatal("late retry ran setup twice")
	}
}

func TestLaunchFailureUsesFreshLog(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "startup.log"), []byte("prior"), 0o600); err != nil {
		t.Fatal(err)
	}
	if installWithLog(filepath.Join(dir, "tray.exe")) == nil {
		t.Fatal("missing daemon unexpectedly launched")
	}
	logs, err := filepath.Glob(filepath.Join(dir, "startup-*.log"))
	if err != nil || len(logs) != 1 {
		t.Fatalf("fallback logs: %v, %v", logs, err)
	}
	data, err := os.ReadFile(logs[0])
	if err != nil || !strings.Contains(string(data), "run savecraftd.exe setup") {
		t.Fatalf("missing recovery: %q, %v", data, err)
	}
}

func TestTrayPollMatchesInstalledSession(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "savecraft-tray.exe")
	staged := exe + ".next.exe"
	status := bootStatus{Generation: "fixture", Version: "1.0"}
	event, err := windows.CreateEvent(nil, 0, 0, pollEvent(exe, "9182", status))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(event)
	for _, tc := range []struct {
		name, image, port string
		replacement       bool
		boot              bootStatus
		want              bool
	}{
		{"installed", exe, "9182", false, status, true},
		{"published", staged, "9182", true, status, true},
		{"direct staged launch", staged, "9182", false, status, false},
		{"outside", filepath.Join(dir, "other", "savecraft-tray.exe"), "9182", false, status, false},
		{"outside update", filepath.Join(dir, "other", "savecraft-tray.exe.next.exe"), "9182", true, status, false},
		{"port", exe, "9183", false, status, false},
		{"version", exe, "9182", false, bootStatus{Version: "2.0", Generation: "fixture"}, false},
		{"generation", exe, "9182", false, bootStatus{Version: "1.0", Generation: "stale"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trayReporterFor(tc.image, tc.port, tc.replacement)(tc.boot)
			result, err := windows.WaitForSingleObject(event, 0)
			if err != nil || (result == windows.WAIT_OBJECT_0) != tc.want {
				t.Fatalf("poll wait = %d, %v, want signal %t", result, err, tc.want)
			}
		})
	}
}
