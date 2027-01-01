package main

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"fyne.io/systray"
	"golang.org/x/sys/windows"
)

// Run the probe in a second copy of the same test image. Its parent
// holds the disposable marker exactly as the pre-marker tray did.
func TestLegacyTrayHolder(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if name := os.Getenv("SAVECRAFT_TEST_TRAY_MUTEX"); name != "" {
		testLegacyTrayProbe(t, exe, name)
		return
	}
	name := `Local\Savecraft_Test_` + rand.Text()
	holder, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(name))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(holder)
	if err := checkLegacyMarker(exe, nil, holder, nil); err != nil {
		t.Fatal("probe counted its own handle")
	}
	// The named holder must be found even before it has a window.
	installed := copyTestImage(t, t.TempDir(), filepath.Base(exe))
	cmd := exec.CommandContext(t.Context(), installed, "-test.run=^TestLegacyTrayHolder$")
	cmd.Env = append(os.Environ(), "SAVECRAFT_TEST_TRAY_MUTEX="+name)
	if output, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("holder check failed (%v) %s", runErr, output)
	}
}

func testLegacyTrayProbe(t *testing.T, exe, name string) {
	t.Helper()
	marker, openErr := windows.OpenMutex(windows.SYNCHRONIZE, false, windows.StringToUTF16Ptr(name))
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer windows.CloseHandle(marker)
	if err := checkLegacyMarker(exe, nil, marker, nil); !errors.Is(err, errLegacyActive) {
		t.Fatalf("missed earlier tray holding the same mutex: %v", err)
	}
	other, createErr := windows.CreateMutex(nil, false, nil)
	if createErr != nil {
		t.Fatal(createErr)
	}
	defer windows.CloseHandle(other)
	if err := checkLegacyMarker(exe, nil, other, nil); err != nil {
		t.Fatal("same image holding a different mutex blocked startup")
	}
	installed := processSet{windows.GetCurrentProcessId(): windows.CurrentProcess()}
	err := checkLegacyMarker(exe, installed, 0, windows.ERROR_ACCESS_DENIED)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("expected unverified local holder to block retirement: %v", err)
	}
}

func TestLegacyMarkerAccess(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := checkLegacyMarker(exe, nil, 0, windows.ERROR_ACCESS_DENIED); err != nil {
		t.Fatalf("inaccessible marker alone blocked operation: %v", err)
	}
	err = checkLegacyMarker(exe, nil, 0, windows.ERROR_INVALID_HANDLE)
	if !errors.Is(err, windows.ERROR_INVALID_HANDLE) {
		t.Fatalf("unexpected marker error lost: %v", err)
	}
}

func TestLegacyTrayCandidates(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	// This process is a matching Go image. With no verifiable marker,
	// reaching its image check will block the operation.
	probe := legacyProbe{target: "savecraft-tray.exe", user: user.User.Sid}
	for _, tc := range []struct {
		name   string
		window bool
		want   error
	}{
		{"other.exe", false, nil},
		{"other.exe", true, windows.ERROR_ACCESS_DENIED},
		{"SAVECRAFT-TRAY.EXE", false, windows.ERROR_ACCESS_DENIED},
		{"savecraft-tray.exe.next.exe", false, windows.ERROR_ACCESS_DENIED},
	} {
		err := probe.inspect(windows.GetCurrentProcessId(), tc.name, tc.window)
		if !errors.Is(err, tc.want) {
			t.Errorf("%q window=%t: %v", tc.name, tc.window, err)
		}
	}
}

func TestRetireLegacyTrayRequiresAbsoluteTarget(t *testing.T) {
	if err := guardInstalled(".", nil); err == nil {
		t.Fatal("accepted relative shutdown target")
	}
}

// Exercise the pinned systray window and message loop in a disposable child.
// Only the private marker is shared. No installed tray participates.
func TestRetireLegacyTrayWindow(t *testing.T) {
	const key = "SAVECRAFT_TEST_TRAY_WINDOW"
	if name := os.Getenv(key); name != "" {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		marker, err := windows.OpenMutex(windows.MUTEX_ALL_ACCESS, false, windows.StringToUTF16Ptr(name))
		if err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(marker)
		systray.Run(nil, nil)
		return
	}
	name := `Local\Savecraft_Test_` + rand.Text()
	marker, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(name))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(marker)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	exe := copyTestImage(t, dir, installedTrayName)
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestRetireLegacyTrayWindow$")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), key+"="+name)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if t.Failed() {
			cancel()
		}
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}()
	// A headless Windows runner can lack Explorer. The hidden window
	// still receives WM_CLOSE even when the icon cannot be registered.
	pid := uint32(cmd.Process.Pid)
	for {
		trays, err := legacyWindows()
		if err != nil {
			t.Fatal(err)
		}
		if trays[pid] != 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("waiting for child tray window")
		case <-time.After(25 * time.Millisecond):
		}
	}
	// A supervisor outside the approved installation must block both
	// operations without receiving the shutdown request.
	installed := filepath.Join(t.TempDir(), "savecraft-tray.exe")
	err = checkReadyMarker(installed, 0, windows.ERROR_ACCESS_DENIED)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("missed outside holder: %v", err)
	}
	if err := checkReadyMarker(exe, 0, windows.ERROR_ACCESS_DENIED); err != nil {
		t.Fatalf("inaccessible marker blocked the ready tray: %v", err)
	}
	foreign, err := windows.CreateWellKnownSid(windows.WinNullSid)
	if err != nil {
		t.Fatal(err)
	}
	probe := legacyProbe{target: exe, user: foreign, marker: marker}
	if err := probe.inspect(pid, filepath.Base(exe), true); err != nil {
		t.Fatalf("foreign user blocked retirement: %v", err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	probe.user = user.User.Sid
	if err := probe.inspect(pid, "renamed.exe", true); !errors.Is(err, errLegacyActive) {
		t.Fatalf("missed renamed holder with tray window: %v", err)
	}
	tray := installedComponent{path: exe}
	defer tray.close()
	if err := tray.pin(); err != nil {
		t.Fatal(err)
	}
	if err := tray.inspect(pid, installedTrayName, user.User.Sid); err != nil {
		t.Fatal(err)
	}
	if err := checkLegacyMarker(exe, tray.running, marker, nil); err != nil {
		t.Fatalf("approved holder blocked maintenance: %v", err)
	}
	if err := checkLegacyMarker(exe, tray.running, 0, windows.ERROR_ACCESS_DENIED); err != nil {
		t.Fatalf("inaccessible marker blocked maintenance of the approved holder: %v", err)
	}
	blocked := errors.New("floor check failed")
	if err := guardInstalled(dir, func() (string, error) { return exe, blocked }); !errors.Is(err, blocked) {
		t.Fatalf("lost guard rejection: %v", err)
	}
	if err := guardInstalled(dir, func() (string, error) { return "", nil }); err != nil {
		t.Fatalf("fresh install: %v", err)
	}
	if err := guardInstalled(dir, func() (string, error) { return installed, nil }); err == nil {
		t.Fatal("accepted a different installation")
	}
	if err := checkLegacyMarker(exe, nil, marker, nil); !errors.Is(err, errLegacyActive) {
		t.Fatalf("unapproved shutdown: %v", err)
	}
	if err := guardInstalled(dir, func() (string, error) { return exe, nil }); err != nil {
		t.Fatal(err)
	}
	if err := checkLegacyMarker(exe, nil, marker, nil); err != nil {
		t.Fatalf("holder survived shutdown: %v", err)
	}
}
