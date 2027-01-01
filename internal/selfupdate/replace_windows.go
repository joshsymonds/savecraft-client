//go:build windows

package selfupdate

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func openUpdateHandle(path string) (windows.Handle, error) {
	from, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, fmt.Errorf("encode stage path: %w", err)
	}
	handle, err := windows.CreateFile(
		from,
		windows.DELETE|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return 0, fmt.Errorf("open update file: %w", err)
	}
	return handle, nil
}

// The daemon may still map the predecessor. If ordinary deletion fails,
// request a POSIX unlink without forcing an image section check.
func removeRollback(path string) error {
	err := clearStage(path)
	removeErr, ok := errors.AsType[*os.PathError](err)
	if !ok || removeErr.Op != "remove" || !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return err
	}
	handle, err := openUpdateHandle(path)
	if err != nil {
		return err
	}
	defer closeUpdateHandle(handle)
	return unlinkHandle(handle)
}

func unlinkHandle(handle windows.Handle) error {
	// FILE_DISPOSITION_INFO_EX is a DWORD. A byte array can land at
	// an unaligned stack address and Windows rejects the buffer.
	flags := uint32(windows.FILE_DISPOSITION_DELETE | windows.FILE_DISPOSITION_POSIX_SEMANTICS)
	err := windows.SetFileInformationByHandle(
		handle, windows.FileDispositionInfoEx,
		(*byte)(unsafe.Pointer(&flags)), // #nosec G103 -- pointer to the aligned DWORD for this call.
		uint32(unsafe.Sizeof(flags)),
	)
	if err != nil {
		return fmt.Errorf("unlink rollback image: %w", err)
	}
	return nil
}

// Prefer a normal rename. For an in-use executable request Windows' POSIX
// rename semantics, so interruption cannot strand the only daemon at .old.
// Fail closed on filesystems that cannot perform the atomic replacement.
func publish(src, target string) error {
	if err := os.Rename(src, target); err == nil {
		return nil
	} else if os.IsNotExist(err) {
		return fmt.Errorf("rename component: %w", err)
	}
	handle, err := openUpdateHandle(src)
	if err != nil {
		return fmt.Errorf("open stage for rename: %w", err)
	}
	defer closeUpdateHandle(handle)
	absolute, err := filepath.Abs(target)
	if err != nil {
		return fmt.Errorf("resolve component target: %w", err)
	}
	name, err := windows.UTF16FromString(absolute)
	if err != nil {
		return fmt.Errorf("encode component target: %w", err)
	}
	type renameInfo struct {
		_      uint32         // Flags
		_      windows.Handle // RootDirectory
		length uint32
		name   [1]uint16
	}
	// Follow the native FILE_RENAME_INFO alignment without casting the
	// variable-length buffer to a pointer to a fixed-size structure.
	const offset = unsafe.Offsetof(renameInfo{}.name)
	const width = 2 // UTF-16 code unit in bytes.
	size := uint64(offset) + uint64(len(name))*width
	if size > math.MaxUint32 {
		return errors.New("component rename exceeds Windows buffer size")
	}
	buf := make([]byte, size)
	binary.LittleEndian.PutUint32(buf, windows.FILE_RENAME_REPLACE_IF_EXISTS|windows.FILE_RENAME_POSIX_SEMANTICS)
	// FileNameLength does not include the terminating NUL.
	binary.LittleEndian.PutUint32(buf[unsafe.Offsetof(renameInfo{}.length):], uint32(size)-uint32(offset)-width)
	for i, unit := range name {
		binary.LittleEndian.PutUint16(buf[int(offset)+i*width:], unit)
	}
	err = windows.SetFileInformationByHandle(handle, windows.FileRenameInfoEx, &buf[0], uint32(size))
	if err != nil {
		return fmt.Errorf("replace running component: %w", err)
	}
	return nil
}

// Capture the live file ID before the parent publishes the ready image.
// A normal restart and a first installation have no predecessor to reap.
func capturePredecessor() func() {
	exe, err := os.Executable()
	path := StartupPath(exe)
	if err != nil || path == exe {
		return nil
	}
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil
	}
	prior, err := f.Stat()
	_ = f.Close()
	if err != nil || !prior.Mode().IsRegular() {
		return nil
	}
	return func() {
		// Windows can deny deletion of the last link until the parent
		// returns from Finish. Keep the instance lock during the retry.
		const attempts = 40
		const retryInterval = 50 * time.Millisecond
		tick := time.NewTicker(retryInterval)
		defer tick.Stop()
		for range attempts {
			cleanupErr := reapPredecessor(path+rollbackSuffix, prior)
			if cleanupErr == nil || errors.Is(cleanupErr, os.ErrNotExist) {
				return
			}
			if !errors.Is(cleanupErr, windows.ERROR_ACCESS_DENIED) &&
				!errors.Is(cleanupErr, windows.ERROR_SHARING_VIOLATION) {
				break
			}
			<-tick.C
		}
		fmt.Fprintln(os.Stderr, "could not retire previous daemon image")
	}
}

func reapPredecessor(backup string, prior os.FileInfo) error {
	handle, err := openUpdateHandle(backup)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(handle), backup)
	defer file.Close()
	current, err := file.Stat()
	if err != nil {
		return fmt.Errorf("inspect retained daemon: %w", err)
	}
	if !current.Mode().IsRegular() || !os.SameFile(prior, current) {
		return errors.New("retained daemon changed")
	}
	return unlinkHandle(handle)
}
