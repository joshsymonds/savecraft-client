package main

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

type legacyProbe struct {
	target        string
	marker        windows.Handle
	user          *windows.SID
	pinned        *installedComponent
	bootstrapOnly bool
}

func (probe legacyProbe) scanPinned() error {
	tray := installedComponent{path: probe.target}
	defer tray.close()
	if err := tray.pin(); err != nil {
		return err
	}
	probe.pinned = &tray
	return probe.scan(nil)
}

func forEachProcess(visit func(uint32, string) error) error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return fmt.Errorf("snapshot processes: %w", err)
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if entry.ProcessID == 0 || entry.ProcessID == windows.GetCurrentProcessId() {
			continue
		}
		name := windows.UTF16ToString(entry.ExeFile[:])
		if err := visit(entry.ProcessID, name); err != nil {
			return err
		}
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return fmt.Errorf("enumerate processes: %w", err)
	}
	return nil
}

// Legacy discovery can veto startup or maintenance. Only the MSI guard
// can authorize a shutdown, using the verified installed image handles.
func (probe legacyProbe) scan(installed processSet) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("identify current user: %w", err)
	}
	probe.user = user.User.Sid
	if probe.pinned != nil && probe.bootstrapOnly {
		// A launch path can be reused. Require both processes to map the
		// same pinned image before exempting the bootstrap.
		match, err := matchesInstalled(windows.CurrentProcess(), probe.target, probe.pinned.file, probe.user)
		if err != nil {
			return err
		}
		if !match {
			return errors.New("cannot verify current tray image")
		}
	}
	// A renamed supervisor still has the systray window. Include named
	// trays even during initialization or in a different session.
	trays, err := legacyWindows()
	if err != nil {
		return err
	}
	return forEachProcess(func(pid uint32, name string) error {
		if installed[pid] != 0 {
			return nil
		}
		if err := probe.inspect(pid, name, trays[pid] != 0); err != nil {
			return fmt.Errorf("inspect legacy tray (PID %d): %w", pid, err)
		}
		return nil
	})
}

func (p legacyProbe) inspect(pid uint32, name string, hasWindow bool) error {
	named := legacyTrayName(p.target, name)
	if !named && !hasWindow {
		return nil
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		// An exited PID is gone. Don't infer a local holder from an
		// inaccessible process and an inaccessible global marker.
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) ||
			(errors.Is(err, windows.ERROR_ACCESS_DENIED) && (!named || p.marker == 0)) {
			return nil
		}
		return fmt.Errorf("open process: %w", err)
	}
	defer windows.CloseHandle(process)
	own, err := processOwnedBy(process, p.user)
	if err != nil || !own {
		return err
	}
	var path [32768]uint16
	size := uint32(len(path))
	if err = windows.QueryFullProcessImageName(process, 0, &path[0], &size); err != nil {
		if named {
			return fmt.Errorf("query process image: %w", err)
		}
		return nil
	}
	image := windows.UTF16ToString(path[:size])
	if p.pinned != nil && (!p.bootstrapOnly || !hasWindow) && componentName(image, p.target) {
		if err := p.pinned.inspect(pid, name, p.user); err != nil || p.pinned.running[pid] != 0 {
			return err
		}
	}
	return p.checkImage(pid, process, image)
}

func (p legacyProbe) checkImage(pid uint32, process windows.Handle, image string) error {
	var holder windows.Handle
	held, err := legacyTrayConflict(p.target, image, func() (bool, error) {
		if p.marker == 0 {
			return false, fmt.Errorf("cannot verify legacy tray mutex: %w", windows.ERROR_ACCESS_DENIED)
		}
		var checkErr error
		holder, checkErr = windows.OpenProcess(
			windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_DUP_HANDLE|windows.SYNCHRONIZE,
			false,
			pid,
		)
		if checkErr != nil {
			return false, fmt.Errorf("open tray handles: %w", checkErr)
		}
		if checkErr := compareObjects.Find(); checkErr != nil {
			return false, fmt.Errorf("resolve object comparison: %w", checkErr)
		}
		same, _, _ := compareObjects.Call(uintptr(process), uintptr(holder))
		if same == 0 {
			return false, errors.New("tray process changed during inspection")
		}
		return holdsLegacyMutex(holder, p.marker)
	})
	if holder != 0 {
		defer windows.CloseHandle(holder)
	}
	if err != nil || !held {
		return err
	}
	return errLegacyActive
}

var errLegacyActive = errors.New("earlier Savecraft tray still active")

func processOwnedBy(process windows.Handle, user *windows.SID) (bool, error) {
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return false, fmt.Errorf("open process token: %w", err)
	}
	defer token.Close()
	owner, err := token.GetTokenUser()
	if err != nil {
		return false, fmt.Errorf("identify process owner: %w", err)
	}
	return owner.User.Sid.Equals(user), nil
}

func legacyWindows() (map[uint32]windows.HWND, error) {
	trays := make(map[uint32]windows.HWND)
	if err := windows.EnumWindows(windows.NewCallback(findLegacyWindow), unsafe.Pointer(&trays)); err != nil {
		return nil, fmt.Errorf("enumerate tray windows: %w", err)
	}
	return trays, nil
}

func findLegacyWindow(hwnd windows.HWND, trays *map[uint32]windows.HWND) uintptr {
	var class [64]uint16
	if _, err := windows.GetClassName(hwnd, &class[0], int32(len(class))); err == nil &&
		windows.UTF16ToString(class[:]) == "SystrayClass" {
		var pid uint32
		if _, err := windows.GetWindowThreadProcessId(hwnd, &pid); err == nil {
			(*trays)[pid] = hwnd
		}
	}
	return 1
}

// Use fyne.io/systray's normal Quit message. Never fall back to killing
// by name or PID, even for a hung or cross-session predecessor.
func closeInstalledTray(pid uint32, holder windows.Handle) error {
	// A concurrent login can still be creating the hidden tray window.
	var hwnd windows.HWND
	for range 50 {
		trays, err := legacyWindows()
		if err != nil {
			return err
		}
		if hwnd = trays[pid]; hwnd != 0 {
			break
		}
		state, err := windows.WaitForSingleObject(holder, 100)
		if err != nil {
			return fmt.Errorf("wait for tray window: %w", err)
		}
		if state == windows.WAIT_OBJECT_0 {
			return nil
		}
	}
	post := windows.NewLazySystemDLL("user32.dll").NewProc("PostMessageW")
	state, err := windows.WaitForSingleObject(holder, 0)
	if err != nil || state != uint32(windows.WAIT_TIMEOUT) {
		return errors.New("tray changed before shutdown")
	}
	var owner uint32
	if _, err := windows.GetWindowThreadProcessId(hwnd, &owner); err != nil || owner != pid {
		return errors.New("cannot locate installed tray window")
	}
	const wmClose = 0x0010
	if ok, _, postErr := post.Call(uintptr(hwnd), wmClose, 0, 0); ok == 0 {
		return fmt.Errorf("request tray exit: %w", postErr)
	}
	state, err = windows.WaitForSingleObject(holder, 5000)
	if err != nil {
		return fmt.Errorf("confirm tray exit: %w", err)
	}
	if state != windows.WAIT_OBJECT_0 {
		return errors.New("earlier tray did not exit within five seconds")
	}
	return nil
}

//nolint:gochecknoglobals // Resolve the system procedure once across installer readiness samples.
var compareObjects = windows.NewLazySystemDLL("kernelbase.dll").NewProc("CompareObjectHandles")

// PROCESS_HANDLE_SNAPSHOT_INFORMATION starts with two ULONG_PTRs, followed
// by PROCESS_HANDLE_TABLE_ENTRY_INFO records.
func holdsLegacyMutex(process, marker windows.Handle) (bool, error) {
	type handleEntry struct {
		value                                    windows.Handle
		handles, pointers                        uintptr
		access, objectType, attributes, reserved uint32
	}
	// The native query takes a uint32 byte count. Grow until it fits
	// or doubling would overflow the native size argument.
	for size := uint32(16384); size != 0; size *= 2 {
		buf := make([]uintptr, uintptr(size)/unsafe.Sizeof(uintptr(0)))
		var used uint32
		err := windows.NtQueryInformationProcess(process, windows.ProcessHandleInformation,
			unsafe.Pointer(&buf[0]), size, &used)
		if errors.Is(err, windows.STATUS_INFO_LENGTH_MISMATCH) {
			continue
		}
		header := 2 * unsafe.Sizeof(buf[0])
		if err != nil {
			return false, fmt.Errorf("snapshot tray handles: %w", err)
		}
		if used > size || uintptr(used) < header ||
			buf[0] > (uintptr(used)-header)/unsafe.Sizeof(handleEntry{}) {
			return false, errors.New("invalid tray handle snapshot")
		}
		entries := unsafe.Slice((*handleEntry)(unsafe.Pointer(&buf[2])), buf[0])
		for _, entry := range entries {
			// Legacy CreateMutexW returned a full-access handle. Compare a
			// temporary copy with no rights and leave the source untouched.
			if entry.access != windows.MUTEX_ALL_ACCESS {
				continue
			}
			var copyHandle windows.Handle
			dupErr := windows.DuplicateHandle(process, entry.value, windows.CurrentProcess(), &copyHandle, 0, false, 0)
			if dupErr != nil {
				return false, fmt.Errorf("duplicate mutex handle: %w", dupErr)
			}
			same, _, _ := compareObjects.Call(uintptr(marker), uintptr(copyHandle))
			_ = windows.CloseHandle(copyHandle)
			if same != 0 {
				return true, nil
			}
		}
		return false, nil
	}
	return false, errors.New("tray handle snapshot too large")
}
