package selfupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/selfupdate/updatefile"
	"github.com/joshsymonds/savecraft-client/internal/version"
)

// SetTrayTarget configures the expected tray even when the file is missing.
// The daemon serializes checks and application, including manual retries.
func (u *HTTPUpdater) SetTrayTarget(path string, activate func(context.Context, string) error) {
	u.trayPath = path
	u.activateTray = activate
	if runtime.GOOS == windowsOS && path != "" {
		u.cleanupInterruptedTray()
	}
}

// The Windows daemon owns the tray target before starting update checks.
// Preserve an empty restore marker and checkpoint an unpublished attempt
// before removing its stage, even if no new release will be offered.
func (u *HTTPUpdater) cleanupInterruptedTray() {
	staged := u.trayPath + stageSuffix
	stage, err := os.Lstat(staged)
	if err != nil && !os.IsNotExist(err) {
		return
	}
	if stage != nil && (!stage.Mode().IsRegular() || stage.Size() == 0) {
		return
	}
	if !clearRollbackLink(u.trayPath) || stage == nil {
		return
	}
	prior, err := u.readTrayRecord()
	if err == nil && u.writeTrayRecord(prior) == nil {
		cleanupTempFiles(staged)
	}
}

func atLeast(release, floor string) bool {
	return release != "" && (release == floor || version.IsNewer(release, floor))
}

func matchesDigest(ctx context.Context, path, digest string) bool {
	if path == "" {
		return false
	}
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return false
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxComponentBytes {
		return false
	}
	// Bound the read even if the image grows after Stat.
	reader := io.LimitReader(file, maxComponentBytes+1)
	hash := sha256.New()
	const chunk = 64 << 10
	buf := make([]byte, chunk)
	var total int
	for ctx.Err() == nil {
		n, readErr := reader.Read(buf)
		total += n
		if total > maxComponentBytes {
			return false
		}
		_, _ = hash.Write(buf[:n])
		if readErr != nil {
			return errors.Is(readErr, io.EOF) && hex.EncodeToString(hash.Sum(nil)) == digest
		}
	}
	return false
}

var errTrayOlder = fmt.Errorf("%w: refusing tray older than installed release", daemon.ErrUpdateVersion)

func releaseFloor(info *daemon.UpdateInfo) updatefile.TrayFloor {
	return updatefile.TrayFloor{Version: info.Version, SHA256: info.SHA256}
}

func (u *HTTPUpdater) needsTray(
	ctx context.Context,
	info *daemon.UpdateInfo,
	available bool,
	current string,
) (bool, *daemon.TrayCheckError) {
	if u.trayPath == "" {
		return available && atLeast(info.Version, current) && atLeast(info.Version, u.currentVersion), nil
	}
	// A matching signed image checkpoints the journal even without Apply.
	release := info.Version
	unlock, err := lockTarget(u.trayPath)
	if err != nil {
		return false, &daemon.TrayCheckError{Version: release, Cause: err}
	}
	defer unlock()
	if !available {
		info = nil
	}
	record, err := u.checkTrayFloor(info, current)
	if err != nil {
		// An unavailable release cannot settle a missing or damaged tray.
		if (errors.Is(err, errTrayOlder) || errors.Is(err, ErrNoPlatform)) && !record.Retry &&
			u.trayIntact(ctx, record) {
			return false, nil
		}
		// A withdrawn release below the floor cannot be the retry target.
		if errors.Is(err, errTrayOlder) {
			release = u.trayMinimum(record, current)
		}
		return false, &daemon.TrayCheckError{Version: release, Cause: err}
	}
	if record.Retry || !matchesDigest(ctx, u.trayPath, info.SHA256) {
		return true, nil
	}
	if err = u.writeTrayRecord(updatefile.TrayRecord{TrayFloor: releaseFloor(info)}); err != nil {
		return false, &daemon.TrayCheckError{Version: release, Cause: err}
	}
	return false, nil
}

func (u *HTTPUpdater) trayMinimum(record updatefile.TrayRecord, current string) string {
	if record.Version != "" {
		return record.Version
	}
	if version.IsNewer(current, u.currentVersion) {
		return current
	}
	return u.currentVersion
}

func (u *HTTPUpdater) trayIntact(ctx context.Context, record updatefile.TrayRecord) bool {
	if record.Observed {
		return installedVersion(u.trayPath, trayVersionFlag) == record.Version
	}
	// Without build metadata or a signed digest, file presence proves nothing.
	return record.Version != "" && matchesDigest(ctx, u.trayPath, record.SHA256)
}

func (u *HTTPUpdater) installTray(ctx context.Context, info *daemon.UpdateInfo, payload []byte) error {
	if st, err := os.Lstat(u.trayPath); err == nil && !st.Mode().IsRegular() {
		return fmt.Errorf("%w: unexpected tray target type", daemon.ErrUpdateStorage)
	}
	// Resolve an interrupted attempt before reusing its staging slot.
	prior, err := u.checkTrayFloor(info, u.currentVersion)
	if err != nil {
		return err
	}
	// Checkpoint the previous result before changing the staging slot:
	// a second interruption must not reinterpret the first publication.
	if writeErr := u.writeTrayRecord(prior); writeErr != nil {
		return writeErr
	}
	staged, err := stageBinary(bytes.NewReader(payload), u.trayPath)
	if err != nil {
		return fmt.Errorf("%w: stage tray: %w", daemon.ErrUpdateStorage, err)
	}
	daemon.ObserveUpdateStage(ctx, pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_STAGED)
	next := releaseFloor(info)
	inFlight := prior
	inFlight.Pending = &next
	if err = u.writeTrayRecord(inFlight); err != nil {
		cleanupTempFiles(staged)
		return err
	}
	daemon.ObserveUpdateStage(ctx, pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_INSTALLING)
	if u.activateTray == nil {
		if err = publish(staged, u.trayPath); err != nil {
			err = fmt.Errorf("%w: publish tray: %w", daemon.ErrUpdateStorage, err)
		}
	} else {
		err = u.activateTray(ctx, u.trayPath)
	}
	if err != nil {
		if errors.Is(err, errRolledBack) {
			daemon.ObserveUpdateStage(ctx, pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_ROLLED_BACK)
		}
		published, inspectErr := updatefile.TrayPublished(u.trayPath)
		if errors.Is(err, errRolledBack) || (inspectErr == nil && !published) {
			// Either the child never published or it restored the old image.
			if undoErr := u.writeTrayRecord(prior); undoErr != nil {
				// Leave the stage as evidence that publication did not occur.
				return errors.Join(err, undoErr)
			}
			cleanupTempFiles(staged)
		}
		return err
	}
	return u.writeTrayRecord(updatefile.TrayRecord{TrayFloor: next})
}

func (u *HTTPUpdater) checkTrayFloor(info *daemon.UpdateInfo, current string) (updatefile.TrayRecord, error) {
	record, err := u.readTrayRecord()
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return updatefile.TrayRecord{}, fmt.Errorf("%w: %w", daemon.ErrUpdateStorage, err)
		}
		return updatefile.TrayRecord{}, fmt.Errorf("%w: %w", daemon.ErrUpdateVersion, err)
	}
	// MSI may have installed a newer tray outside this cache. Checkpoint
	// that observation even when the signed manifest has not caught up.
	installed := installedVersion(u.trayPath, trayVersionFlag)
	if version.IsNewer(installed, record.Version) {
		record = updatefile.TrayRecord{TrayFloor: updatefile.TrayFloor{Version: installed}, Observed: true}
		if writeErr := u.writeTrayRecord(record); writeErr != nil {
			return updatefile.TrayRecord{}, writeErr
		}
	}
	if info == nil {
		return record, ErrNoPlatform
	}
	// With no independent tray metadata, retain both daemon floors.
	if record.Version == "" {
		if !atLeast(info.Version, current) || !atLeast(info.Version, u.currentVersion) {
			return record, errTrayOlder
		}
		return record, nil
	}
	if !record.Observed && record.Version == info.Version && info.SHA256 != record.SHA256 {
		return updatefile.TrayRecord{}, fmt.Errorf("%w: refusing inconsistent tray release", daemon.ErrUpdateVersion)
	}
	if !atLeast(info.Version, record.Version) {
		return record, errTrayOlder
	}
	return record, nil
}

// Recreate the stage as a rollback marker before the atomic restore. The
// backup disappears in that rename, even if the journal rewrite never runs.
// Failure to create the marker must not prevent restoring the working image.
func restoreTray(previous, path string) error {
	marker, err := freshFile(path + stageSuffix)
	if err == nil {
		err = marker.Close()
	}
	if restoreErr := publish(previous, path); restoreErr != nil {
		return errors.Join(restoreErr, err)
	}
	return nil
}

func (u *HTTPUpdater) trayRecordPath() string {
	return updatefile.TrayRecordPath(u.cacheDir, u.trayPath)
}

func (u *HTTPUpdater) readTrayRecord() (updatefile.TrayRecord, error) {
	record, err := updatefile.ReadTrayRecord(u.cacheDir, u.trayPath)
	if err != nil {
		return record, fmt.Errorf("read tray journal: %w", err)
	}
	return record, nil
}

func (u *HTTPUpdater) writeTrayRecord(record updatefile.TrayRecord) error {
	if err := u.persistTrayRecord(record); err != nil {
		return fmt.Errorf("%w: tray journal: %w", daemon.ErrUpdateStorage, err)
	}
	return nil
}

func (u *HTTPUpdater) persistTrayRecord(record updatefile.TrayRecord) error {
	target := u.trayRecordPath()
	if record.Version == "" && record.Pending == nil {
		return clearStage(target)
	}
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode tray release: %w", err)
	}
	if err = os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		return fmt.Errorf("create tray cache: %w", err)
	}
	if previous, readErr := updatefile.ReadTrayJournal(target); readErr == nil && bytes.Equal(previous, data) {
		return nil
	}
	file, err := freshFile(target + ".tmp")
	if err != nil {
		return fmt.Errorf("stage tray release: %w", err)
	}
	defer cleanupTempFiles(file.Name())
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	if writeErr := errors.Join(err, file.Close()); writeErr != nil {
		return fmt.Errorf("write tray release: %w", writeErr)
	}
	return publish(file.Name(), target)
}

// Validate every redirect too, without mutating a shared HTTP client.
func (u *HTTPUpdater) pinnedClient() *http.Client {
	client := *u.client
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := u.validateUpdateOrigin(req.URL.String()); err != nil {
			return err
		}
		if u.client.CheckRedirect != nil {
			return u.client.CheckRedirect(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &client
}

const trayVersionFlag = "main.releaseVersion="

// Read the release ldflag without executing the installed file. Older builds
// have no version metadata and use the daemon and recorded release floors.
func installedVersion(path, flag string) string {
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, setting := range info.Settings {
		if setting.Key == "-ldflags" {
			for _, arg := range strings.Fields(setting.Value) {
				if value, ok := strings.CutPrefix(arg, flag); ok {
					return value
				}
			}
		}
	}
	return ""
}
