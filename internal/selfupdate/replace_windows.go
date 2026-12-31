//go:build windows

package selfupdate

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Prefer a normal rename. For an in-use executable request Windows' POSIX
// rename semantics, so interruption cannot strand the only daemon at .old.
// Fail closed on filesystems that cannot perform the atomic replacement.
func publish(src, target string) error {
	if err := os.Rename(src, target); err == nil {
		return nil
	} else if os.IsNotExist(err) {
		return fmt.Errorf("rename component: %w", err)
	}
	from, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return fmt.Errorf("encode stage path: %w", err)
	}
	handle, err := windows.CreateFile(
		from,
		windows.DELETE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		0,
		0,
	)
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
