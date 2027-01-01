package envfile

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// Secure does not chmod files on Windows.
func sharedFile(_ os.FileInfo) bool { return false }

// Never reopen or truncate a pre-existing file. Windows closes the
// exclusive handle and deletes the lock even if setup terminates.
func lockDirectory(dir string) (*os.File, error) {
	path := filepath.Join(dir, ".registration.lock")
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, fmt.Errorf("profile lock path: %w", err)
	}
	h, err := windows.CreateFile(name, windows.DELETE, 0, nil, windows.CREATE_NEW, windows.FILE_FLAG_DELETE_ON_CLOSE, 0)
	if err != nil {
		return nil, fmt.Errorf("lock profile directory: %w", err)
	}
	return os.NewFile(uintptr(h), path), nil
}
