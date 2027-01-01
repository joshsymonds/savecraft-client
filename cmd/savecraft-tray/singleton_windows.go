//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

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
	marker, err := openLegacyMarker()
	if err == nil {
		defer windows.CloseHandle(marker)
	}
	return checkStartupMarker(exe, marker, err)
}

func checkStartupMarker(exe string, marker windows.Handle, err error) error {
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) || !strings.EqualFold(filepath.Base(exe), installedTrayName) {
		return checkLegacyMarker(exe, nil, marker, err)
	}
	// The scheduled --bootstrap runs this image until setup sees our
	// first poll. It never creates a tray window.
	return legacyTrayError(legacyProbe{target: exe, bootstrapOnly: true}.scanPinned())
}

func openLegacyMarker() (windows.Handle, error) {
	// OpenMutex rejects a zero access mask. Request only wait access.
	marker, err := windows.OpenMutex(windows.SYNCHRONIZE, false, windows.StringToUTF16Ptr(`Global\Savecraft_Tray`))
	if err != nil {
		return 0, fmt.Errorf("open legacy tray mutex: %w", err)
	}
	return marker, nil
}

func inspectLegacyTray(target string, installed processSet) error {
	marker, err := openLegacyMarker()
	if err == nil {
		defer windows.CloseHandle(marker)
	}
	return checkLegacyMarker(target, installed, marker, err)
}

func checkReadyTray(exe string) error {
	marker, err := openLegacyMarker()
	if err == nil {
		defer windows.CloseHandle(marker)
	}
	return checkReadyMarker(exe, marker, err)
}

func checkReadyMarker(exe string, marker windows.Handle, err error) error {
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return checkLegacyMarker(exe, nil, marker, err)
	}
	// The poll event identifies the installed path. Only exempt processes
	// mapped to that exact image under this account.
	return legacyProbe{target: exe}.scanPinned()
}

func checkLegacyMarker(target string, installed processSet, marker windows.Handle, err error) error {
	switch {
	case errors.Is(err, windows.ERROR_FILE_NOT_FOUND):
		return nil
	case err == nil:
		err = legacyProbe{target: target, marker: marker}.scan(installed)
	case errors.Is(err, windows.ERROR_ACCESS_DENIED):
		// Another login's marker alone proves nothing about this user.
		// A plausible local holder still blocks, but can never be closed.
		err = legacyProbe{target: target}.scan(installed)
	}
	return legacyTrayError(err)
}

func legacyTrayError(err error) error {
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
