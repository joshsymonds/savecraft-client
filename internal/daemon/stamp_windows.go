package daemon

import (
	"io/fs"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Capture identity and change time together on a fully shared metadata
// handle. Close it before the game can replace the next member.
func observationStamp(path string, info fs.FileInfo) (fileStamp, bool) {
	if !info.Mode().IsRegular() || info.Sys() == nil {
		return fileStamp{}, false
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fileStamp{}, false
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return fileStamp{}, false
	}
	defer windows.CloseHandle(h)
	var id windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &id) != nil ||
		id.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fileStamp{}, false
	}
	var basic struct {
		Creation, Access, Write, Change windows.Filetime
		Attributes, Padding             uint32
	}
	if windows.GetFileInformationByHandleEx(
		h,
		windows.FileBasicInfo,
		(*byte)(unsafe.Pointer(&basic)),
		uint32(unsafe.Sizeof(basic)),
	) != nil {
		return fileStamp{}, false
	}
	inode := uint64(id.FileIndexHigh)<<32 | uint64(id.FileIndexLow)
	return fileStamp{
		device: uint64(id.VolumeSerialNumber),
		inode:  inode,
		size:   int64(id.FileSizeHigh)<<32 | int64(id.FileSizeLow),
		modified: time.Unix(
			0,
			basic.Write.Nanoseconds(),
		),
		changed: time.Unix(0, basic.Change.Nanoseconds()),
	}, inode != 0
}
