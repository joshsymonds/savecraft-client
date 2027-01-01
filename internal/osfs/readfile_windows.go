//go:build windows

package osfs

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows makes "read a file the game is about to replace" genuinely hard:
//
//   - Go's os.ReadFile opens with only FILE_SHARE_READ | FILE_SHARE_WRITE
//     (golang/go#32088), so the game's save commit — write Level.sav.tmp,
//     rename it over Level.sav — fails with a sharing violation for as
//     long as the read handle is open. Observed live as Palworld's "could
//     not save" whenever the daemon read a save member mid-autosave.
//   - Adding FILE_SHARE_DELETE is necessary but NOT sufficient: it lets
//     the game delete the file under us, but a rename-OVER a file with
//     any open handle still fails (ACCESS_DENIED) — proven by this
//     package's own Windows CI tests.
//
// The full fix is the mechanism Windows Search and AV scanners use: take
// a Read-Handle (RH) oplock (FSCTL_REQUEST_OPLOCK with CACHE_READ |
// CACHE_HANDLE) on the read handle. When the game's rename/delete
// collides, the filesystem breaks the oplock and HOLDS the game's
// operation until our handle closes — and our reads are short, so the
// game waits a few milliseconds instead of erroring. If the oplock can't
// be granted (non-NTFS, exotic filters), we degrade to the plain
// share-everything handle, which is still strictly better than stdlib.
const (
	fsctlRequestOplock            = 0x00090240
	oplockLevelCacheRead          = 0x00000001
	oplockLevelCacheHandle        = 0x00000004
	requestOplockInputFlagRequest = 0x00000001
)

type requestOplockInputBuffer struct {
	StructureVersion     uint16
	StructureLength      uint16
	RequestedOplockLevel uint32
	Flags                uint32
}

type requestOplockOutputBuffer struct {
	StructureVersion    uint16
	StructureLength     uint16
	OriginalOplockLevel uint32
	NewOplockLevel      uint32
	Flags               uint32
	AccessMode          uint32
	ShareMode           uint16
	pad                 uint16
}

// sharedReader is an open read handle that yields to writers: full share
// mode plus a best-effort RH oplock. Split from ReadFileShared so the
// Windows CI tests can hold a read open while asserting a concurrent
// rename-replace succeeds.
type sharedReader struct {
	handle windows.Handle
	offset int64
	// Oplock plumbing. The kernel writes into oplockOut and oplockOv when
	// the oplock breaks, so both must stay alive until the handle closes.
	oplockEvent windows.Handle
	oplockIn    *requestOplockInputBuffer
	oplockOut   *requestOplockOutputBuffer
	oplockOv    *windows.Overlapped
}

func openShared(path string) (*sharedReader, error) {
	pathp, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &operationError{"open member", &os.PathError{Op: "open", Path: path, Err: err}}
	}
	h, err := windows.CreateFile(
		pathp,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OVERLAPPED,
		0,
	)
	if err != nil {
		return nil, &operationError{"open member", &os.PathError{Op: "open", Path: path, Err: err}}
	}
	r := &sharedReader{handle: h}
	r.requestOplock()
	return r, nil
}

// requestOplock takes a best-effort RH oplock on the handle. On success
// the FSCTL completes asynchronously (ERROR_IO_PENDING) and stays pending
// until the oplock breaks; we never need to wait on it — closing the
// handle is our break acknowledgement, and every reader closes within
// milliseconds. Any other outcome (unsupported filesystem, oplock not
// granted) leaves the reader working without one.
func (r *sharedReader) requestOplock() {
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return
	}
	in := &requestOplockInputBuffer{
		StructureVersion:     1,
		StructureLength:      uint16(unsafe.Sizeof(requestOplockInputBuffer{})),
		RequestedOplockLevel: oplockLevelCacheRead | oplockLevelCacheHandle,
		Flags:                requestOplockInputFlagRequest,
	}
	out := &requestOplockOutputBuffer{}
	ov := &windows.Overlapped{HEvent: event}
	err = windows.DeviceIoControl(
		r.handle,
		fsctlRequestOplock,
		(*byte)(unsafe.Pointer(in)),
		uint32(unsafe.Sizeof(*in)),
		(*byte)(unsafe.Pointer(out)),
		uint32(unsafe.Sizeof(*out)),
		nil,
		ov,
	)
	if err != windows.ERROR_IO_PENDING {
		// Immediate completion (or refusal) means no oplock is held.
		windows.CloseHandle(event)
		return
	}
	r.oplockEvent = event
	r.oplockIn = in
	r.oplockOut = out
	r.oplockOv = ov
}

// Read uses explicit offsets because the shared oplock handle is overlapped.
func (r *sharedReader) Read(dst []byte) (int, error) {
	return readChunk(context.Background(), r, dst)
}

func readChunk(ctx context.Context, r *sharedReader, dst []byte) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(event)
	ov := windows.Overlapped{Offset: uint32(r.offset & 0xffffffff), OffsetHigh: uint32(r.offset >> 32), HEvent: event}
	var done uint32
	err = windows.ReadFile(r.handle, dst[:min(len(dst), 1<<20)], &done, &ov)
	if err == windows.ERROR_IO_PENDING {
		// Cancel only this transfer, never the RH oplock. Drain completion
		// before releasing the buffer, OVERLAPPED or either handle.
		canceled := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			_ = windows.CancelIoEx(r.handle, &ov)
			close(canceled)
		})
		err = windows.GetOverlappedResult(r.handle, &ov, &done, true)
		if !stop() {
			<-canceled
			err = ctx.Err()
		}
	}
	runtime.KeepAlive(dst)
	if err == windows.ERROR_HANDLE_EOF || (done == 0 && err == nil) {
		return 0, io.EOF
	}
	r.offset += int64(done)
	return int(done), err
}

// Close releases the handle (which also acknowledges any in-progress
// oplock break, letting a waiting writer proceed) and then the oplock
// plumbing that had to outlive it.
func (r *sharedReader) Close() error {
	err := windows.CloseHandle(r.handle)
	if r.oplockEvent != 0 {
		windows.CloseHandle(r.oplockEvent)
	}
	// The kernel may write into these until the handle is gone.
	runtime.KeepAlive(r.oplockIn)
	runtime.KeepAlive(r.oplockOut)
	runtime.KeepAlive(r.oplockOv)
	return err
}

// ReadFileShared reads the file at path without making a concurrent
// rename-replace or delete by another process fail (see the package
// comment above: full share mode + RH oplock; writers wait out our
// milliseconds-long read instead of erroring).
func ReadFileShared(path string) ([]byte, error) {
	path = filepath.Clean(path)
	r, err := openShared(path)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var info windows.ByHandleFileInformation
	var size int64
	if windows.GetFileInformationByHandle(r.handle, &info) == nil {
		size = int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow)
	}
	data := make([]byte, 0, size+1)
	for {
		if len(data) == cap(data) {
			data = append(data, 0)
			data = data[:len(data)-1]
		}
		n, readErr := r.Read(data[len(data):cap(data)])
		data = data[:len(data)+n]
		if readErr == io.EOF {
			return data, nil
		}
		if readErr != nil {
			return nil, &operationError{"read save", &os.PathError{Op: "read", Path: path, Err: readErr}}
		}
	}
}

func openedPath(r *sharedReader) (string, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(r.handle, &info); err != nil {
		return "", err
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return "", fs.ErrPermission
	}
	buf := make([]uint16, windows.MAX_PATH)
	for {
		n, err := windows.GetFinalPathNameByHandle(r.handle, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if n >= uint32(len(buf)) {
			buf = make([]uint16, n+1)
			continue
		}
		name := windows.UTF16ToString(buf[:n])
		if strings.HasPrefix(name, `\\?\UNC\`) {
			return `\\` + name[8:], nil
		}
		return strings.TrimPrefix(name, `\\?\`), nil
	}
}
