// Package selfupdate checks for and applies daemon binary updates.
package selfupdate

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
	"github.com/joshsymonds/savecraft-client/internal/manifest"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/selfupdate/updatefile"
	"github.com/joshsymonds/savecraft-client/internal/signing"
	"github.com/joshsymonds/savecraft-client/internal/version"
)

const (
	defaultUpdateTimeout = 120 * time.Second
	maxManifestBytes     = updatefile.MaxManifestBytes
	maxComponentBytes    = 128 << 20
)

// ErrNoPlatform indicates the manifest has no update for the requested platform.
var ErrNoPlatform = errors.New("no update available for platform")

// ErrUpToDate indicates the current version is already at or ahead of the manifest version.
var ErrUpToDate = daemon.ErrUpToDate

// HTTPUpdater checks a remote manifest for daemon updates and applies them.
// Downloads are unauthenticated — the install worker serves public binaries.
type HTTPUpdater struct {
	installURL string
	pubKey     ed25519.PublicKey
	// manifestPubKey verifies the detached manifest signature. It is always the
	// embedded release key in production and is never disableable (R3); tests in
	// this package override it with a generated key.
	manifestPubKey ed25519.PublicKey
	// currentVersion is the running daemon's compiled-in version (ldflag
	// main.version). It is baked into the signed binary, so it is an
	// unforgeable anti-rollback floor — NOT the env-derived runtime version
	// (which an attacker could lower). Apply refuses any daemon update not strictly
	// newer than this (finding 5.3 / R8).
	currentVersion string
	cacheDir       string
	client         *http.Client
	trayPath       string
	checkedDaemon  daemon.UpdateInfo
	checkedTray    daemon.UpdateInfo
	// A stable poll must not invalidate a pending immutable selection.
	targetDaemon, targetTray daemon.UpdateInfo
	activateTray             func(context.Context, string) error
	restart                  *Restart
}

// Option configures an HTTPUpdater.
type Option func(*HTTPUpdater)

// WithHTTPClient overrides the default HTTP client used for update requests.
func WithHTTPClient(c *http.Client) Option {
	return func(u *HTTPUpdater) { u.client = c }
}

// Manifest is the daemon update manifest served at
// <install>/daemon/manifest.json (built by BuildManifest at release time).
// Platforms and Tray are keyed by runtime.GOOS-runtime.GOARCH — the key a
// daemon computes for itself in Check — never by artifact file name.
type Manifest struct {
	Version          string                       `json:"version"`
	Ed25519PublicKey string                       `json:"ed25519PublicKey,omitempty"`
	Platforms        map[string]daemon.UpdateInfo `json:"platforms"`
	Tray             map[string]daemon.UpdateInfo `json:"tray"`
}

// New creates an HTTPUpdater that checks installURL for updates.
// currentVersion MUST be the compiled-in build version (ldflag main.version),
// not an env-derived value — it is the anti-rollback floor.
func New(
	installURL string, pubKey ed25519.PublicKey, cacheDir, currentVersion string, opts ...Option,
) *HTTPUpdater {
	updater := &HTTPUpdater{
		installURL:     strings.TrimRight(installURL, "/"),
		pubKey:         pubKey,
		manifestPubKey: signing.PublicKey(),
		currentVersion: currentVersion,
		cacheDir:       cacheDir,
		client:         &http.Client{Timeout: defaultUpdateTimeout},
	}
	for _, opt := range opts {
		opt(updater)
	}
	return updater
}

// Check returns the components that need replacement from a single verified release.
func (u *HTTPUpdater) Check(ctx context.Context, currentVersion, platform string) (*daemon.CheckResult, error) {
	release, err := u.fetchManifest(ctx, u.installURL+"/daemon/manifest.json")
	if err != nil {
		return nil, err
	}
	if !daemon.ValidUpdateVersion(u.currentVersion, release.Version) {
		return nil, daemon.ErrUpdateVersion
	}
	result, err := u.selectComponents(ctx, release, currentVersion, platform)
	if result != nil {
		u.checkedDaemon, u.checkedTray = checkedRecords(result)
	}
	return result, err
}

// CheckVersion resolves only an immutable release. A notice supplies no
// download authority. Even a valid signature from another release won't do.
func (u *HTTPUpdater) CheckVersion(ctx context.Context, current, platform, target string) (*daemon.CheckResult, error) {
	if !daemon.ValidUpdateVersion(u.currentVersion, target) {
		return nil, daemon.ErrUpdateVersion
	}
	if !atLeast(target, current) || !atLeast(target, u.currentVersion) {
		return nil, ErrUpToDate
	}
	release, err := u.fetchManifest(ctx, u.installURL+"/daemon/v"+target+"/manifest.json")
	if err != nil {
		return nil, err
	}
	if release.Version != target {
		return nil, daemon.ErrUpdateVersion
	}
	entry, ok := release.Platforms[platform]
	if !ok {
		return nil, ErrNoPlatform
	}
	tray, present := release.Tray[platform]
	if (entry.Version != "" && entry.Version != target) || (tray.Version != "" && tray.Version != target) {
		return nil, daemon.ErrUpdateVersion
	}
	if target == u.currentVersion && u.trayPath != "" && !present {
		return nil, &daemon.TrayCheckError{Version: target, Cause: ErrNoPlatform}
	}

	// Keep the checked records for each channel separate. A partial
	// success can still leave a verified daemon available for installation.
	result, err := u.selectComponents(ctx, release, current, platform)
	if result != nil {
		u.targetDaemon, u.targetTray = checkedRecords(result)
	}
	return result, err
}

func checkedRecords(result *daemon.CheckResult) (binary, tray daemon.UpdateInfo) {
	if result.Daemon != nil {
		binary = *result.Daemon
	}
	if result.Tray != nil {
		tray = *result.Tray
	}
	return binary, tray
}

func (u *HTTPUpdater) fetchManifest(ctx context.Context, url string) (*Manifest, error) {
	ctx, cancel := context.WithTimeout(ctx, defaultUpdateTimeout)
	defer cancel()
	manifestBytes, err := u.fetchBytes(ctx, url, maxManifestBytes)
	if err != nil {
		return nil, fmt.Errorf("fetch manifest: %w", err)
	}
	sigBytes, err := u.fetchBytes(ctx, url+".sig", ed25519.SignatureSize)
	if err != nil {
		// A missing/unreachable signature must never downgrade to "skip
		// verification" — it is a hard failure.
		return nil, fmt.Errorf("fetch manifest signature: %w", err)
	}

	// Verify the detached signature over the literal manifest bytes BEFORE
	// reading any field (R2: verify-then-parse, never the reverse).
	parsed, err := manifest.VerifyAndParse[Manifest](u.manifestPubKey, manifestBytes, sigBytes)
	if err != nil {
		return nil, fmt.Errorf("verify manifest: %w", err)
	}

	return &parsed, nil
}

func (u *HTTPUpdater) selectComponents(
	ctx context.Context,
	parsed *Manifest,
	currentVersion, platform string,
) (*daemon.CheckResult, error) {
	daemonInfo, hasDaemon := parsed.Platforms[platform]
	trayInfo, hasTray := parsed.Tray[platform]
	if !hasDaemon && !hasTray {
		return nil, ErrNoPlatform
	}
	result := &daemon.CheckResult{}
	release := parsed.Version
	if hasDaemon && version.IsNewer(release, currentVersion) && version.IsNewer(release, u.currentVersion) {
		daemonInfo.Version = release
		result.Daemon = &daemonInfo
	}
	trayInfo.Version = release
	needed, failure := u.needsTray(ctx, &trayInfo, hasTray, currentVersion)
	if ctx.Err() != nil {
		return nil, fmt.Errorf("check tray: %w", ctx.Err())
	}
	if failure != nil {
		if result.Daemon == nil {
			return nil, failure
		}
		return result, failure
	}
	if needed {
		result.Tray = &trayInfo
	}
	if result.Daemon == nil && result.Tray == nil {
		return nil, ErrUpToDate
	}
	return result, nil
}

// fetchBytes bounds both fixed and streamed responses before verification.
func (u *HTTPUpdater) fetchBytes(ctx context.Context, rawURL string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	if pinErr := u.validateUpdateOrigin(rawURL); pinErr != nil {
		return nil, pinErr
	}
	resp, err := u.pinnedClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("request %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s returned %d", rawURL, resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", rawURL, err)
	}
	return body, nil
}

// validateUpdateOrigin enforces that rawURL is an https URL whose host exactly
// matches the host of the build-time-pinned install origin (u.installURL). The
// pin is derived locally and never from the manifest or the server-pushed
// SourceUpdateAvailable message (R6, finding 4.1). An empty or unparseable
// install origin fails closed: no update is trusted.
func (u *HTTPUpdater) validateUpdateOrigin(rawURL string) error {
	if err := manifest.RequirePinnedHTTPS(rawURL, u.installURL); err != nil {
		return fmt.Errorf("%w: refusing update: %w", daemon.ErrUpdateOrigin, err)
	}
	return nil
}

func (u *HTTPUpdater) validateComponent(info *daemon.UpdateInfo, tray bool) error {
	// Pin both URLs to the locally-trusted install origin BEFORE any network
	// access. This is the chokepoint for the server-pushed SourceUpdateAvailable
	// path as well as the manifest path (finding 4.1, R6).
	if err := u.validateUpdateOrigin(info.URL); err != nil {
		return err
	}
	if err := u.validateUpdateOrigin(info.SignatureURL); err != nil {
		return err
	}

	// Only the exact signed tray record, at the configured sibling path,
	// may use the independent tray floor checked under the target lock.
	if tray {
		if *info != u.checkedTray && *info != u.targetTray {
			return fmt.Errorf("%w: refusing unchecked tray", daemon.ErrUpdateVersion)
		}
		return nil
	}
	if !version.IsNewer(info.Version, u.currentVersion) {
		return fmt.Errorf(
			"%w: refusing update: version %q is not newer than running %q (anti-rollback)",
			daemon.ErrUpdateVersion,
			info.Version,
			u.currentVersion,
		)
	}
	return nil
}

// SetRestart keeps the daemon target reserved across the tray attempt,
// graceful shutdown and publication. Configure before starting checks.
func (u *HTTPUpdater) SetRestart(r *Restart) { u.restart = r }

// Apply reserves a verified daemon for Restart.Prepare. A tray can finish
// independently, including when its daemon is already current.
func (u *HTTPUpdater) Apply(ctx context.Context, info *daemon.UpdateInfo, binaryPath string) error {
	tray := u.trayPath != "" && binaryPath == u.trayPath
	if err := u.validateComponent(info, tray); err != nil {
		return err
	}
	unlock, err := lockTarget(binaryPath)
	if err != nil {
		return err
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	// Recheck the installed image under the same lock held through publication.
	// Another service may have advanced it since this process checked.
	if tray {
		if _, err = u.checkTrayFloor(info, u.currentVersion); err != nil {
			return err
		}
		payload, downloadErr := u.downloadVerified(ctx, info)
		if downloadErr != nil {
			return downloadErr
		}
		return u.installTray(ctx, info, payload)
	}
	staged, err := u.stageDaemon(ctx, info, binaryPath)
	if err != nil {
		return err
	}
	if u.restart != nil {
		if reserveErr := u.restart.reserveTarget(binaryPath, unlock, staged); reserveErr != nil {
			return reserveErr
		}
		unlock = nil // Prepare or Finish releases the reservation.
	}
	return nil
}

// Another service may already have published this release. Only reuse the
// live image when it matches the exact entry from the verified manifest.
func (u *HTTPUpdater) stageDaemon(ctx context.Context, info *daemon.UpdateInfo, path string) (bool, error) {
	live := installedVersion(path, "main.version=")
	if live != "" && !version.IsNewer(info.Version, live) {
		if live == info.Version && (*info == u.checkedDaemon || *info == u.targetDaemon) &&
			matchesDigest(ctx, path, info.SHA256) {
			return false, nil
		}
		return false, fmt.Errorf("%w: daemon release no newer than installed %q", daemon.ErrUpdateVersion, live)
	}
	payload, err := u.downloadVerified(ctx, info)
	if err != nil {
		return false, err
	}
	if _, err = stageBinary(bytes.NewReader(payload), path); err != nil {
		return false, fmt.Errorf("%w: stage daemon: %w", daemon.ErrUpdateStorage, err)
	}
	return true, nil
}

// A redirect can fail the origin check inside the HTTP client. Preserve
// that decision when classifying download failures.
func downloadFailure(part string, err error) error {
	var step daemon.UpdateError
	if errors.As(err, &step) {
		return fmt.Errorf("download %s: %w", part, err)
	}
	return fmt.Errorf("%w %s: %w", daemon.ErrUpdateDownload, part, err)
}

func (u *HTTPUpdater) downloadVerified(ctx context.Context, info *daemon.UpdateInfo) ([]byte, error) {
	daemon.ObserveUpdateStage(ctx, pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_DOWNLOADING)
	binaryBytes, err := u.fetchBytes(ctx, info.URL, maxComponentBytes)
	if err != nil {
		return nil, downloadFailure("binary", err)
	}
	sigBytes, err := u.fetchBytes(ctx, info.SignatureURL, ed25519.SignatureSize)
	if err != nil {
		return nil, downloadFailure("signature", err)
	}
	if verifyErr := signing.Verify(u.pubKey, binaryBytes, sigBytes); verifyErr != nil {
		return nil, fmt.Errorf("%w: %w", daemon.ErrUpdateSignature, verifyErr)
	}
	actualHash := sha256.Sum256(binaryBytes)
	if actualHex := hex.EncodeToString(actualHash[:]); actualHex != info.SHA256 {
		return nil, fmt.Errorf("%w: got %s, want %s", daemon.ErrUpdateChecksum, actualHex, info.SHA256)
	}
	daemon.ObserveUpdateStage(ctx, pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_VERIFIED)
	return binaryBytes, nil
}

// cleanupTempFiles removes locally selected stage and rollback files best-effort.
func cleanupTempFiles(paths ...string) {
	for _, path := range paths {
		dir, name := filepath.Split(path)
		root, err := os.OpenRoot(filepath.Clean(dir))
		if err != nil {
			continue
		}
		if cleanupErr := errors.Join(root.Remove(name), root.Close()); cleanupErr != nil {
			// A later update can reclaim a stale stage under the target lock.
			continue
		}
	}
}
