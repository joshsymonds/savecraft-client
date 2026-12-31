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
	"unsafe"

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
		marker, openErr := windows.OpenMutex(windows.SYNCHRONIZE, false, windows.StringToUTF16Ptr(name))
		if openErr != nil {
			t.Fatal(openErr)
		}
		defer windows.CloseHandle(marker)
		if err := scanLegacyTray(exe, marker, false); !errors.Is(err, errLegacyActive) {
			t.Fatalf("missed earlier tray holding the same mutex: %v", err)
		}
		if err := scanLegacyTray(exe, marker, true); !errors.Is(err, errLegacyActive) {
			t.Fatalf("outside holder should block retirement: %v", err)
		}
		other, createErr := windows.CreateMutex(nil, false, nil)
		if createErr != nil {
			t.Fatal(createErr)
		}
		defer windows.CloseHandle(other)
		if err := scanLegacyTray(exe, other, false); err != nil {
			t.Fatal("same image holding a different mutex blocked startup")
		}
		return
	}
	name := `Local\Savecraft_Test_` + rand.Text()
	holder, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(name))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(holder)
	if err := scanLegacyTray(exe, holder, false); err != nil {
		t.Fatal("probe counted its own handle")
	}
	// The new installation has a different image path and basename.
	installed := filepath.Join(t.TempDir(), "savecraft-tray.exe")
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installed, data, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), installed, "-test.run=^TestLegacyTrayHolder$")
	cmd.Env = append(os.Environ(), "SAVECRAFT_TEST_TRAY_MUTEX="+name)
	if output, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("holder check failed (%v) %s", runErr, output)
	}
}

func TestRetireLegacyTrayRequiresAbsoluteTarget(t *testing.T) {
	if err := retireLegacyTray("savecraft-tray.exe"); err == nil {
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
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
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
	match := legacyWindow{pid: uint32(cmd.Process.Pid)}
	for match.hwnd == 0 {
		if err := windows.EnumWindows(windows.NewCallback(findLegacyWindow), unsafe.Pointer(&match)); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("waiting for child tray window")
		case <-time.After(25 * time.Millisecond):
		}
	}
	if err := scanLegacyTray(exe, marker, false); !errors.Is(err, errLegacyActive) {
		t.Fatalf("expected read-only conflict: %v", err)
	}
	if err := scanLegacyTray(exe, marker, true); err != nil {
		t.Fatal(err)
	}
	if err := scanLegacyTray(exe, marker, false); err != nil {
		t.Fatalf("holder survived shutdown: %v", err)
	}
}
