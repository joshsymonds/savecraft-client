package svcmgr

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

// TrayPollEvent identifies the installed tray polling this daemon in the current session.
func TrayPollEvent(app, exe, port, version, generation string) *uint16 {
	key := strings.Join([]string{strings.ToLower(filepath.Clean(exe)), port, version, generation}, "\x00")
	return windows.StringToUTF16Ptr(fmt.Sprintf(`Local\Savecraft_Tray_%s_Ready_%x`, app, sha256.Sum256([]byte(key))))
}

// WaitTrayPoll requires a fresh acknowledgement from the installed tray.
// Allow two polling intervals for the tray to observe a ready daemon.
func WaitTrayPoll(app, exe, port, version, generation string) bool {
	name := TrayPollEvent(app, exe, port, version, generation)
	event, err := windows.CreateEvent(nil, 0, 0, name)
	if event == 0 {
		return false
	}
	// CreateEvent also returns a handle for an existing event. Never
	// accept a signal left over from another waiter.
	ready := false
	if err == nil {
		const timeout = 6 * time.Second
		result, waitErr := windows.WaitForSingleObject(event, uint32(timeout/time.Millisecond))
		ready = waitErr == nil && result == windows.WAIT_OBJECT_0
	}
	return windows.CloseHandle(event) == nil && ready
}
