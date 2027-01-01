package main

import (
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// Model the scheduled bootstrap waiting for setup while the interactive
// tray starts. Both run the same temporary image, with no tray window yet.
func TestBootstrapWithForeignLegacyMarker(t *testing.T) {
	const role = "SAVECRAFT_TEST_BOOTSTRAP_ROLE"
	run := func(image, mode string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), image, "-test.run=^TestBootstrapWithForeignLegacyMarker$")
		cmd.Env = append(os.Environ(), role+"="+mode)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s failed (%v) %s", mode, err, output)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	switch mode := os.Getenv(role); mode {
	case "":
		run(copyTestImage(t, t.TempDir(), installedTrayName), "bootstrap")
	case "bootstrap":
		name := `Local\Savecraft_Test_` + rand.Text()
		holder, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(name))
		if err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(holder)
		run(exe, name)
		run(copyTestImage(t, t.TempDir(), installedTrayName), "outside")
	case "outside":
		err := checkStartupMarker(exe, 0, windows.ERROR_ACCESS_DENIED)
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Fatalf("same build at another path must still block startup: %v", err)
		}
	default:
		err := checkLegacyMarker(exe, nil, 0, windows.ERROR_ACCESS_DENIED)
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Fatalf("unfiltered scan missed the waiting bootstrap: %v", err)
		}
		if err := checkStartupMarker(exe, 0, windows.ERROR_ACCESS_DENIED); err != nil {
			t.Fatalf("waiting bootstrap blocked the first tray poll: %v", err)
		}
		marker, err := windows.OpenMutex(windows.SYNCHRONIZE, false, windows.StringToUTF16Ptr(mode))
		if err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(marker)
		if err := checkStartupMarker(exe, marker, nil); !errors.Is(err, errLegacyActive) {
			t.Fatalf("ignored a verified legacy mutex holder: %v", err)
		}
	}
}

func TestBootstrapScanStillChecksTrayWindow(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	tray := installedComponent{path: exe}
	defer tray.close()
	if err := tray.pin(); err != nil {
		t.Fatal(err)
	}
	probe := legacyProbe{target: exe, user: user.User.Sid, pinned: &tray, bootstrapOnly: true}
	pid, name := windows.GetCurrentProcessId(), filepath.Base(exe)
	if err := probe.inspect(pid, name, false); err != nil {
		t.Fatalf("windowless bootstrap blocked startup: %v", err)
	}
	if err := probe.inspect(pid, name, true); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("treated a tray window as a bootstrap: %v", err)
	}
}
