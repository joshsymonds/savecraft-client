package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/windows"

	installer "github.com/joshsymonds/savecraft-client/install/windows"
)

const ownerFile = ".savecraft-setup-v1"

// rand.Text uses at least 26 base32 characters.
var attemptName = regexp.MustCompile(`^msi-[A-Z2-7]{26,}$`)

// Keep one attempt per application. A fresh source path keeps a surviving
// child process from using the next attempt's media. Never scan the profile
// for directories that just happen to share the old temporary name prefix.
func withStaging(base, app string, data []byte, use func(string) error) error {
	if app != "savecraft" && app != "savecraft-staging" {
		return errors.New("unknown setup application")
	}
	root := filepath.Join(filepath.Clean(base), "SavecraftSetup-"+app)
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create setup directory: %w", err)
	}
	// The setup mutex is session-local. Also exclude other sessions using
	// the same profile until cleanup has finished.
	lock, err := openStaged(root, windows.GENERIC_READ|windows.DELETE, 0, true)
	if err != nil {
		return err
	}
	defer lock.Close()
	defer deleteStaged(lock) //nolint:errcheck // A nonempty directory must survive for retry.

	old, err := onlyEntry(lock)
	if err != nil {
		return err
	}
	if old != "" {
		if !attemptName.MatchString(old) {
			return errors.New("unexpected setup directory")
		}
		if cleanupErr := cleanAttempt(filepath.Join(root, old), app); cleanupErr != nil {
			return cleanupErr
		}
	}

	temp := filepath.Join(root, "msi-"+rand.Text())
	if err = os.Mkdir(temp, 0700); err != nil {
		return fmt.Errorf("create setup attempt: %w", err)
	}
	defer cleanAttempt(temp, app) //nolint:errcheck // Retry reclaims busy media before writing another copy.
	dir, err := openStaged(temp, windows.GENERIC_READ, windows.FILE_SHARE_READ, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	if markErr := writeNew(filepath.Join(temp, ownerFile), nil); markErr != nil {
		return markErr
	}
	source := filepath.Join(temp, app+".msi")
	if writeErr := writeNew(source, data); writeErr != nil {
		return writeErr
	}
	pin, err := pinPackage(source, sha256.Sum256(data))
	if err != nil {
		return err
	}
	defer pin.Close()
	return use(source)
}

func writeNew(path string, data []byte) error {
	f, err := os.OpenFile(filepath.Clean(path), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("create setup file: %w", err)
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

// Release the conversion copy before the main install. The outer cleanup
// also covers inspection failures that never reach this point.
func withUpdate(source string, reg installer.Registration, use func(string) error) error {
	if !packageName(reg.Filename) {
		return errors.New("invalid installer filename")
	}
	digest, err := hex.DecodeString(reg.Digest)
	if err != nil || len(digest) != sha256.Size {
		return errors.New("missing package digest")
	}
	path := filepath.Join(filepath.Dir(source), "update")
	dir, err := openStaged(path, windows.GENERIC_READ, windows.FILE_SHARE_READ, true)
	if err != nil {
		return err
	}
	defer cleanUpdate(path) //nolint:errcheck // Outer cleanup retries after upgrade.
	defer dir.Close()
	pin, err := pinPackage(filepath.Join(path, reg.Filename), [sha256.Size]byte(digest))
	if err != nil {
		return err
	}
	defer pin.Close()
	return use(pin.Name())
}

func pinPackage(path string, want [sha256.Size]byte) (*os.File, error) {
	file, err := openStaged(path, windows.GENERIC_READ, windows.FILE_SHARE_READ, false)
	if err != nil {
		return nil, err
	}
	hash := sha256.New()
	if _, err = io.Copy(hash, file); err != nil || [sha256.Size]byte(hash.Sum(nil)) != want {
		return nil, errors.Join(errors.New("setup package changed"), file.Close())
	}
	return file, nil
}

func packageName(name string) bool {
	return filepath.IsLocal(name) && filepath.Base(name) == name && strings.EqualFold(filepath.Ext(name), ".msi")
}

func onlyEntry(dir *os.File) (string, error) {
	const ambiguous = 2
	names, err := dir.Readdirnames(ambiguous)
	if errors.Is(err, io.EOF) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read setup directory: %w", err)
	}
	if len(names) != 1 {
		return "", errors.New("ambiguous setup contents")
	}
	return names[0], nil
}

func cleanAttempt(path, app string) error {
	dir, err := openStaged(path, windows.GENERIC_READ|windows.DELETE, 0, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	owner, err := openStaged(filepath.Join(path, ownerFile), windows.GENERIC_READ|windows.DELETE, 0, false)
	if errors.Is(err, os.ErrNotExist) {
		// Interrupted before marking the directory or after removing the marker.
		return deleteStaged(dir)
	}
	if err != nil {
		return err
	}
	mediaErr := cleanMedia(path, app, owner)
	if cleanupErr := errors.Join(mediaErr, owner.Close()); cleanupErr != nil {
		return cleanupErr
	}
	return deleteStaged(dir)
}

func cleanMedia(path, app string, owner *os.File) error {
	if info, err := owner.Stat(); err != nil || info.Size() != 0 {
		return errors.New("unexpected setup marker")
	}
	// Inspection may have died before reporting the legacy filename.
	updateErr := cleanUpdate(filepath.Join(path, "update"))
	sourceErr := removePackage(filepath.Join(path, app+".msi"))
	if err := errors.Join(updateErr, sourceErr); err != nil {
		return err
	}
	return deleteStaged(owner)
}

func cleanUpdate(path string) error {
	dir, err := openStaged(path, windows.GENERIC_READ|windows.DELETE, 0, true)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	name, err := onlyEntry(dir)
	if err != nil {
		return err
	}
	if name != "" {
		if !packageName(name) {
			return errors.New("unexpected setup update")
		}
		if removeErr := removePackage(filepath.Join(path, name)); removeErr != nil {
			return removeErr
		}
	}
	return deleteStaged(dir)
}

func removePackage(path string) error {
	file, err := openStaged(path, windows.FILE_READ_ATTRIBUTES|windows.DELETE, 0, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	return deleteStaged(file)
}

// Check and delete through the same handle. Never follow a junction into
// another directory or change a file shared with another path.
func openStaged(path string, access, share uint32, directory bool) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, fmt.Errorf("invalid setup path: %w", err)
	}
	handle, err := windows.CreateFile(name, access, share, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, fmt.Errorf("open setup path: %w", err)
	}
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(handle, &info); err != nil ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		(info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory ||
		(!directory && info.NumberOfLinks != 1) {
		return nil, errors.Join(errors.New("unexpected setup path"), windows.CloseHandle(handle))
	}
	return os.NewFile(uintptr(handle), path), nil
}

func deleteStaged(file *os.File) error {
	remove := byte(1)
	handle := windows.Handle(file.Fd())
	if err := windows.SetFileInformationByHandle(handle, windows.FileDispositionInfo, &remove, 1); err != nil {
		return fmt.Errorf("remove setup path: %w", err)
	}
	return nil
}
