//go:build windows

package svcmgr

import (
	"errors"
	"fmt"

	"golang.org/x/sys/windows"
)

// Match the per-user installation across login sessions, keeping staging
// and production separate even when the status port is overridden.
func daemonMutexName(appName string) (*uint16, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("get daemon user: %w", err)
	}
	return windows.UTF16PtrFromString(`Global\Savecraft_Daemon_` + user.User.Sid.String() + "_" + appName)
}

// WithDaemonInstance runs the daemon only if this process creates the mutex.
// Existence is the lock, so no goroutine needs to own a Windows thread.
// Windows closes the handle even on os.Exit or a crash.
func WithDaemonInstance(appName string, run func() error) error {
	name, err := daemonMutexName(appName)
	if err != nil {
		return err
	}

	handle, err := windows.CreateMutex(nil, false, name)
	if handle != 0 {
		defer windows.CloseHandle(handle)
	}
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		// CreateMutex also returns an open handle in this case.
		return nil
	}
	if err != nil {
		return fmt.Errorf("create daemon mutex: %w", err)
	}
	return run()
}

// DaemonRunning is an advisory check for the tray. Never create the mutex
// here, as that could suppress a concurrent login or update launch.
func DaemonRunning(appName string) (bool, error) {
	name, err := daemonMutexName(appName)
	if err != nil {
		return false, err
	}
	handle, err := windows.OpenMutex(windows.SYNCHRONIZE, false, name)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open daemon mutex: %w", err)
	}
	_ = windows.CloseHandle(handle)
	return true, nil
}
