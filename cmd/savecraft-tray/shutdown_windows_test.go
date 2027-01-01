package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

func copyTestImage(t *testing.T, dir, name string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInstalledImageIdentity(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	other, err := windows.CreateWellKnownSid(windows.WinNullSid)
	if err != nil {
		t.Fatal(err)
	}
	// Model path reuse by giving the probe the reported launch path but
	// a handle to an exact byte-for-byte copy with the same basename.
	replacement := copyTestImage(t, t.TempDir(), filepath.Base(exe))
	for _, tc := range []struct {
		name, target, file string
		sid                *windows.SID
		match, blocked     bool
	}{
		{"current", exe, exe, user.User.Sid, true, false},
		{"reused path", exe, replacement, user.User.Sid, false, true},
		{"other user", exe, exe, other, false, true},
		{"outside namesake", replacement, replacement, user.User.Sid, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, err := windows.CreateFile(windows.StringToUTF16Ptr(tc.file),
				windows.FILE_EXECUTE|windows.SYNCHRONIZE, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer windows.CloseHandle(file)
			match, err := matchesInstalled(windows.CurrentProcess(), tc.target, file, tc.sid)
			if match != tc.match || (err != nil) != tc.blocked {
				t.Fatalf("match=%t, err=%v", match, err)
			}
		})
	}
}

const testDaemonMode = "SAVECRAFT_TEST_MSI_DAEMON"

func runTestDaemon(t *testing.T, mode string) {
	t.Helper()
	api := localapi.NewServer("localhost:0", nil)
	if mode == "current" {
		if err := api.BindProfile(appName); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan struct{})
	api.SetShutdownFunc(func() { close(done) })
	if err := api.Start("fixture"); err != nil {
		t.Fatal(err)
	}
	<-done
	if err := api.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func startTestDaemon(t *testing.T, image, mode string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	cmd := exec.CommandContext(ctx, image, "-test.run=^TestMSIDaemonShutdown$")
	cmd.Env = append(os.Environ(), testDaemonMode+"="+mode)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		if cmd.ProcessState == nil {
			_ = cmd.Wait()
		}
	})
	for {
		addr, err := daemonListener(uint32(cmd.Process.Pid))
		if err != nil {
			t.Fatal(err)
		}
		if addr.IsValid() {
			return cmd
		}
		select {
		case <-ctx.Done():
			t.Fatal("waiting for test daemon")
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func TestMSIDaemonShutdown(t *testing.T) {
	if mode := os.Getenv(testDaemonMode); mode != "" {
		runTestDaemon(t, mode)
		return
	}
	// Two installations with identical binaries on ports unknown to
	// the guard. The historical daemon ignores profile headers.
	dir, other := t.TempDir(), t.TempDir()
	image := copyTestImage(t, dir, daemonBinaryName)
	stage := copyTestImage(t, dir, daemonBinaryName+".next.exe")
	legacy := startTestDaemon(t, copyTestImage(t, other, daemonBinaryName), "historical")
	current := startTestDaemon(t, stage, "current")
	approve := func() (string, error) { return filepath.Join(dir, installedTrayName), nil }
	if err := guardInstalled(dir, approve); err == nil {
		t.Fatal("trusted a staged copy before publication")
	}
	if err := os.Remove(image); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(stage, image); err != nil {
		t.Fatal(err)
	}
	if err := guardInstalled(dir, approve); err != nil {
		t.Fatal(err)
	}
	if err := current.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(image); err != nil {
		t.Fatalf("installed daemon still in use: %v", err)
	}
	if addr, err := daemonListener(uint32(legacy.Process.Pid)); err != nil || !addr.IsValid() {
		t.Fatalf("guard stopped an outside namesake: %v", err)
	}
	if err := guardInstalled(other, func() (string, error) {
		return filepath.Join(other, installedTrayName), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Wait(); err != nil {
		t.Fatal(err)
	}
}
