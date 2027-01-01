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

	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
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
func RestartTray(ctx context.Context, path string) error {
	return trayHandoff{stopTray, restoreTray, relaunchTray}.restart(ctx, path)
}

// The tray singleton and both launches belong to this login session.
func stopTray(path string, childPID int) (string, error) {
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil {
		return "", fmt.Errorf("identify tray session: %w", err)
	}
	return stopSessionTray(path, childPID, session)
}

// Opening the process once binds the identity check, termination and wait
// to one object, even across PID reuse.
func stopSessionTray(path string, childPID int, session uint32) (string, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return "", fmt.Errorf("snapshot tray processes: %w", err)
	}
	defer closeUpdateHandle(snapshot)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if int(entry.ProcessID) == childPID ||
			trayImage(windows.UTF16ToString(entry.ExeFile[:]), filepath.Base(path)) == "" {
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
		var candidate uint32
		if windows.ProcessIdToSessionId(entry.ProcessID, &candidate) != nil || candidate != session {
			closeUpdateHandle(process)
			continue
		}
		var name [32768]uint16
		size := uint32(len(name))
		queryErr := windows.QueryFullProcessImageName(process, 0, &name[0], &size)
		if queryErr == nil {
			if image := trayImage(windows.UTF16ToString(name[:size]), path); image != "" {
				return terminateTray(process, image)
			}
		}
		closeUpdateHandle(process)
	}
	if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return "", nil
	}
	return "", fmt.Errorf("enumerate tray processes: %w", err)
}

func terminateTray(process windows.Handle, path string) (string, error) {
	defer closeUpdateHandle(process)
	if stopErr := windows.TerminateProcess(process, 0); stopErr != nil {
		return "", fmt.Errorf("terminate previous tray: %w", stopErr)
	}
	const stopTimeoutMillis = 30_000
	status, waitErr := windows.WaitForSingleObject(process, stopTimeoutMillis)
	if waitErr != nil {
		return "", fmt.Errorf("wait for previous tray: %w", waitErr)
	}
	if status != windows.WAIT_OBJECT_0 {
		return "", errors.New("tray did not stop")
	}
	return path, nil
}

// Windows can retain the original image name after atomic publication.
// Return the path to relaunch if the next handoff fails.
func trayImage(name, target string) string {
	switch {
	case strings.EqualFold(name, target), strings.EqualFold(name, target+stageSuffix):
		return target
	case strings.EqualFold(name, target+rollbackSuffix):
		return target + rollbackSuffix
	default:
		return ""
	}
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
					fmt.Fprintln(os.Stderr, "could not clean up daemon stage")
				}
			}
			return run()
		})
	}
	name, err := svcmgr.DaemonMutexName(appName)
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
