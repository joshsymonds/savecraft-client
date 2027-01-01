// Package updatefile shares the on-disk update format between the updater
// and Windows setup. Reading a tray release never modifies its journal.
package updatefile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Publication paths and manifest bounds are shared with the journal reader.
const (
	StageSuffix      = ".next.exe"
	RollbackBase     = ".rollback"
	RollbackSuffix   = RollbackBase + StageSuffix
	MaxManifestBytes = 1 << 20
)

// TrayFloor records a tray release independently of daemon replacement.
type TrayFloor struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

// TrayRecord persists an in-flight release before activation. Its stage disappears
// atomically when published. Until confirmation, the same signed release
// must still be offered even if its digest matches the file on disk.
type TrayRecord struct {
	TrayFloor
	// A build flag supplies a version floor, never a trusted payload digest.
	Observed bool       `json:"observed,omitempty"`
	Retry    bool       `json:"retry,omitempty"`
	Pending  *TrayFloor `json:"pending,omitempty"`
}

// TrayRecordPath scopes the journal to one installation in a shared cache.
func TrayRecordPath(cacheDir, trayPath string) string {
	key := sha256.Sum256([]byte(filepath.Clean(trayPath)))
	return filepath.Join(cacheDir, hex.EncodeToString(key[:]), "tray-release.json")
}

const journalKeyAllowance = 256

// MaxTrayJournalBytes allows two releases, each with six-byte JSON
// escapes for every manifest byte plus the fixed record keys.
const MaxTrayJournalBytes = 2 * (6*MaxManifestBytes + journalKeyAllowance)

// ErrJournalSize indicates a journal larger than any valid record.
var ErrJournalSize = errors.New("tray journal exceeds release bounds")

// ReadTrayJournal bounds both the file size and the bytes actually read.
func ReadTrayJournal(path string) ([]byte, error) {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("open tray journal: %w", err)
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat tray journal: %w", err)
	}
	if st.Size() > MaxTrayJournalBytes {
		return nil, ErrJournalSize
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxTrayJournalBytes+1))
	if len(data) > MaxTrayJournalBytes {
		return nil, ErrJournalSize
	}
	if err != nil {
		return nil, fmt.Errorf("read journal: %w", err)
	}
	return data, nil
}

// TrayPublished resolves an interrupted publication from its stage and backup.
func TrayPublished(path string) (bool, error) {
	stage, err := os.Lstat(path + StageSuffix)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect tray stage: %w", err)
	}
	if stage.Size() != 0 {
		return false, nil
	}
	// An empty marker with the backup still present is an incomplete
	// restore. Keep the published floor until the rename succeeds.
	_, err = os.Lstat(path + RollbackSuffix)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect tray backup: %w", err)
	}
	return true, nil
}

// ReadTrayRecord returns the effective release, or a zero record if none exists.
func ReadTrayRecord(cacheDir, trayPath string) (TrayRecord, error) {
	data, err := ReadTrayJournal(TrayRecordPath(cacheDir, trayPath))
	if errors.Is(err, os.ErrNotExist) {
		// Preserve the floor recorded by the prior updater.
		data, err = ReadTrayJournal(filepath.Join(cacheDir, "tray-release.json"))
	}
	if errors.Is(err, os.ErrNotExist) {
		return TrayRecord{}, nil
	}
	if err != nil {
		return TrayRecord{}, fmt.Errorf("read tray release: %w", err)
	}
	var record TrayRecord
	if err = json.Unmarshal(data, &record); err != nil {
		return TrayRecord{}, fmt.Errorf("decode tray release: %w", err)
	}
	if pending := record.Pending; pending != nil {
		if pending.Version == "" || pending.SHA256 == "" {
			return TrayRecord{}, errors.New("refusing incomplete pending release")
		}
		record.Pending = nil
		published, inspectErr := TrayPublished(trayPath)
		if inspectErr != nil {
			return TrayRecord{}, inspectErr
		}
		if !published {
			return record, nil
		}
		record.TrayFloor = *pending
		record.Observed = false
		record.Retry = true
	}
	if record.Version == "" || (record.SHA256 == "" && !record.Observed) {
		return TrayRecord{}, errors.New("refusing incomplete tray release")
	}
	return record, nil
}
