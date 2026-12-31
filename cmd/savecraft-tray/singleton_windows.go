//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// A tray belongs to the interactive session. Avoid suppressing another
// user's login, or confusing the staging and production trays.
func trayObject(name string) *uint16 {
	return windows.StringToUTF16Ptr(`Local\Savecraft_Tray_` + appName + "_" + name)
}

// A surviving pre-marker tray still supervises the same daemon. Do not
// start a competing supervisor. Do not claim the global name ourselves.
func checkLegacyTray() error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate current tray: %w", err)
	}
	return inspectLegacyTray(exe, false)
}

// Called only by the MSI guard with the verified installed tray path.
func retireLegacyTray(target string) error {
	if !filepath.IsAbs(target) {
		return errors.New("expected absolute installed tray path")
	}
	return inspectLegacyTray(target, true)
}

func inspectLegacyTray(target string, retire bool) error {
	marker, err := windows.OpenMutex(windows.SYNCHRONIZE, false, windows.StringToUTF16Ptr(`Global\Savecraft_Tray`))
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return nil
	}
	if err == nil {
		defer windows.CloseHandle(marker)
		err = scanLegacyTray(target, marker, retire)
	}
	if err != nil {
		return fmt.Errorf(
			"exit the earlier Savecraft tray or sign out of previous sessions, then restart Savecraft: %w",
			err,
		)
	}
	return nil
}

func acquireSingleton() (func(), error) {
	if err := checkLegacyTray(); err != nil {
		_ = showToast("Savecraft tray already active", err.Error(), "")
		return nil, err
	}
	mutex, err := windows.CreateMutex(nil, false, trayObject("Instance"))
	if err != nil {
		if mutex != 0 {
			windows.CloseHandle(mutex)
		}
		return nil, fmt.Errorf("acquire tray singleton: %w", err)
	}
	return func() { windows.CloseHandle(mutex) }, nil
}
