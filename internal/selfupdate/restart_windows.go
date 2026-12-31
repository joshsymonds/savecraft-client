//go:build windows

package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

func closeUpdateHandle(handle windows.Handle) {
	if err := windows.CloseHandle(handle); err != nil {
		fmt.Fprintf(os.Stderr, "close update handle: %v\n", err)
	}
}

// InheritLifetime returns nil because the Windows daemon uses an instance mutex.
func InheritLifetime() *os.File                 { return nil }
func (r *Restart) passLifetime(*exec.Cmd) error { return nil }

// RestartTray switches the current installation to its verified tray.
func RestartTray(ctx context.Context, path string) error { return restartTray(ctx, path, stopTray) }

// Only stop this installation's tray. Opening the process once binds the
// identity check, termination and wait to one object, even across PID reuse.
func stopTray(path string, childPID int) (bool, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false, fmt.Errorf("snapshot tray processes: %w", err)
	}
	defer closeUpdateHandle(snapshot)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if int(entry.ProcessID) == childPID ||
			!trayImage(windows.UTF16ToString(entry.ExeFile[:]), filepath.Base(path)) {
			continue
		}
		process, openErr := windows.OpenProcess(
			windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE,
			false,
			entry.ProcessID,
		)
		if openErr != nil {
			continue
		}
		var name [32768]uint16
		size := uint32(len(name))
		queryErr := windows.QueryFullProcessImageName(process, 0, &name[0], &size)
		if queryErr != nil || !trayImage(windows.UTF16ToString(name[:size]), path) {
			closeUpdateHandle(process)
			continue
		}
		return terminateTray(process)
	}
	if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return false, nil
	}
	return false, fmt.Errorf("enumerate tray processes: %w", err)
}

func terminateTray(process windows.Handle) (bool, error) {
	defer closeUpdateHandle(process)
	if stopErr := windows.TerminateProcess(process, 0); stopErr != nil {
		return false, fmt.Errorf("terminate previous tray: %w", stopErr)
	}
	const stopTimeoutMillis = 30_000
	status, waitErr := windows.WaitForSingleObject(process, stopTimeoutMillis)
	if waitErr != nil {
		return false, fmt.Errorf("wait for previous tray: %w", waitErr)
	}
	if status != windows.WAIT_OBJECT_0 {
		return false, errors.New("tray did not stop")
	}
	return true, nil
}

// Windows can retain the original image name after atomic publication.
func trayImage(name, target string) bool {
	return strings.EqualFold(name, target) || strings.EqualFold(name, target+stageSuffix)
}

// WithInstance keeps the per-user instance mutex continuously open. Only
// an activated standby can share its parent's existing handle. Ordinary
// launches (including the tray supervisor) still require exclusive creation.
func WithInstance(appName string, replacement bool, run func() error) error {
	if !replacement {
		return startInstance(appName, func() error {
			// Only a fresh instance owns the daemon stage exclusively. A
			// standby still needs its parent to publish the mapped stage.
			if path, err := os.Executable(); err == nil && clearRollbackLink(path) {
				if err = clearStage(path + stageSuffix); err != nil {
					fmt.Fprintf(os.Stderr, "clean up daemon stage: %v\n", err)
				}
			}
			return run()
		})
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("get handoff user: %w", err)
	}
	// Keep in sync with svcmgr.daemonMutexName. The native test checks
	// interoperability with both WithDaemonInstance and DaemonRunning.
	name, err := windows.UTF16PtrFromString(`Global\Savecraft_Daemon_` + user.User.Sid.String() + "_" + appName)
	if err != nil {
		return fmt.Errorf("handoff mutex name: %w", err)
	}
	handle, err := windows.OpenMutex(windows.SYNCHRONIZE, false, name)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return startInstance(appName, run)
	}
	if err != nil {
		return fmt.Errorf("open handoff mutex: %w", err)
	}
	defer closeUpdateHandle(handle)
	return run()
}

// WithInstance already holds the per-user daemon mutex throughout handoff.
func lockTarget(_ string) (func(), error) { return func() {}, nil }
