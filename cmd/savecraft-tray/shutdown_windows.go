package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var errShutdown = errors.New("cannot confirm installed component shutdown")

// Pin the two fixed MSI destinations through GuardMSI's ownership, flavor
// and version checks and through shutdown. Repair and removal can legitimately
// have missing files. A missing file never authorizes a running process.
func guardInstalled(dir string, guard func() (string, error)) error {
	if !filepath.IsAbs(dir) {
		return errors.New("expected absolute installation directory")
	}
	tray := installedComponent{path: filepath.Join(dir, installedTrayName)}
	daemon := installedComponent{path: filepath.Join(dir, daemonBinaryName)}
	defer tray.close()
	defer daemon.close()
	if err := tray.pin(); err != nil {
		return err
	}
	if err := daemon.pin(); err != nil {
		return err
	}

	target, err := guard()
	if err != nil || target == "" {
		return err
	}
	if !strings.EqualFold(target, tray.path) {
		return errors.New("unexpected approved installation")
	}
	if err := stopInstalled(&tray, &daemon); err != nil {
		return errors.Join(errShutdown, err)
	}
	return nil
}

type processSet map[uint32]windows.Handle

type installedComponent struct {
	path    string
	file    windows.Handle
	running processSet
}

func (c *installedComponent) pin() error {
	c.running = make(processSet)
	file, err := windows.CreateFile(windows.StringToUTF16Ptr(c.path),
		windows.FILE_EXECUTE|windows.SYNCHRONIZE, windows.FILE_SHARE_READ, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("pin installed image: %w", err)
	}
	c.file = file
	return nil
}

func (c *installedComponent) close() {
	if c.file != 0 {
		windows.CloseHandle(c.file)
	}
	for _, handle := range c.running {
		windows.CloseHandle(handle)
	}
}

func (c *installedComponent) stopped() bool {
	for _, process := range c.running {
		if !exited(process) {
			return false
		}
	}
	return true
}

// Verify both components before sending anything. Stop supervision first,
// then look again for a daemon the tray may have started during discovery.
func stopInstalled(tray, daemon *installedComponent) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("identify current user: %w", err)
	}
	scan := func() error {
		return forEachProcess(func(pid uint32, name string) error {
			if err := tray.inspect(pid, name, user.User.Sid); err != nil {
				return err
			}
			return daemon.inspect(pid, name, user.User.Sid)
		})
	}
	if err := scan(); err != nil {
		return err
	}
	if err := inspectLegacyTray(tray.path, tray.running); err != nil {
		return err
	}
	for pid, process := range tray.running {
		if err := closeInstalledTray(pid, process); err != nil && !exited(process) {
			return err
		}
	}
	if err := scan(); err != nil {
		return err
	}
	if !tray.stopped() {
		return errors.New("installed tray still running")
	}
	for pid, process := range daemon.running {
		if err := shutdownDaemon(pid, process); err != nil {
			return err
		}
	}
	if err := scan(); err != nil {
		return err
	}
	if !tray.stopped() || !daemon.stopped() {
		return errors.New("installed component restarted during maintenance")
	}
	return nil
}

func exited(process windows.Handle) bool {
	state, err := windows.WaitForSingleObject(process, 0)
	return err == nil && state == windows.WAIT_OBJECT_0
}

func componentName(name, target string) bool {
	return strings.EqualFold(name, target) || strings.EqualFold(name, target+".next.exe")
}

func (c *installedComponent) inspect(pid uint32, name string, user *windows.SID) error {
	if !componentName(name, filepath.Base(c.path)) || c.running[pid] != 0 {
		return nil
	}
	file := c.file
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION|windows.SYNCHRONIZE, false, pid)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		// Limited access can still rule out an elevated namesake elsewhere.
		// Never authorize shutdown through a limited handle.
		file = 0
		process, err = windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	}
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return nil // Exited after the snapshot.
	}
	if err != nil {
		return fmt.Errorf("open component process: %w", err)
	}
	match, err := matchesInstalled(process, c.path, file, user)
	if match {
		c.running[pid] = process
		return nil
	}
	defer windows.CloseHandle(process)
	if exited(process) {
		return nil
	}
	return err
}

func matchesInstalled(process windows.Handle, target string, file windows.Handle, user *windows.SID) (bool, error) {
	var path [32768]uint16
	size := uint32(len(path))
	if err := windows.QueryFullProcessImageName(process, 0, &path[0], &size); err != nil {
		return false, fmt.Errorf("query component image: %w", err)
	}
	if !componentName(windows.UTF16ToString(path[:size]), target) {
		return false, nil
	}
	own, err := processOwnedBy(process, user)
	if err != nil || !own || file == 0 {
		return false, errors.New("cannot verify installed process ownership")
	}
	// The launch name may outlive a rename. Ask Windows to compare the
	// process's image mapping with the file approved by GuardMSI. This also
	// admits a published .next.exe without trusting a separate staged copy.
	err = windows.NtQueryInformationProcess(process, windows.ProcessImageFileMapping,
		unsafe.Pointer(&file), uint32(unsafe.Sizeof(file)), nil)
	if err != nil {
		return false, fmt.Errorf("verify running component image: %w", err)
	}
	return true, nil
}
