package pluginmgr

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/joshsymonds/savecraft-client/internal/signing"
	"github.com/joshsymonds/savecraft-client/internal/version"
)

// PluginLoader verifies and compiles before invoking a non-nil commit.
// Failure must leave the previous module active. After commit succeeds the
// loader must publish the compiled module without another fallible step.
type PluginLoader interface {
	LoadPluginWithCommit(
		ctx context.Context,
		gameID string,
		wasmBytes, sigBytes []byte, commit func() error,
	) error
}

// Manager orchestrates plugin download, verification, caching, and loading.
type Manager struct {
	registry      Registry
	cache         *Cache
	loader        PluginLoader
	publicKey     ed25519.PublicKey
	manifest      map[string]PluginInfo
	rawManifest   map[string]PluginInfo
	localDir      string
	localHashes   map[string]string // SHA-256 of last-loaded local WASM per gameID
	logger        *slog.Logger
	daemonVersion string // set via WithDaemonVersion; "" disables the min_daemon_version guard
	mu            sync.Mutex
}

// ManagerOption configures a Manager.
type ManagerOption func(*Manager)

// WithDaemonVersion sets the running daemon's version, used to filter
// manifest entries whose min_daemon_version this daemon does not satisfy
// (see filterMinDaemonVersion). Omitting it (the default, "") disables the
// guard entirely — an unknown daemon version is never grounds to filter.
func WithDaemonVersion(v string) ManagerOption {
	return func(m *Manager) { m.daemonVersion = v }
}

// NewManager creates a Manager with the given dependencies.
func NewManager(
	registry Registry,
	cache *Cache,
	loader PluginLoader,
	publicKey ed25519.PublicKey,
	logger *slog.Logger,
	opts ...ManagerOption,
) *Manager {
	mgr := &Manager{
		registry:  registry,
		cache:     cache,
		loader:    loader,
		publicKey: publicKey,
		logger:    logger,
	}
	for _, opt := range opts {
		opt(mgr)
	}
	return mgr
}

// hasNumericComponent reports whether v has at least one dot-separated
// segment that parses as a plain integer — the minimum shape
// version.IsNewer needs to compare meaningfully. A version with none (for
// example "dev", cmd/savecraftd's unstamped default, or "") parses entirely
// to zero in version.IsNewer, which would make IsNewer(minVersion, v) true
// for any non-empty minVersion and so drop every gated plugin.
func hasNumericComponent(v string) bool {
	for _, part := range strings.Split(v, ".") {
		if _, err := strconv.Atoi(part); err == nil {
			return true
		}
	}
	return false
}

// filterMinDaemonVersion drops manifest entries whose MinDaemonVersion this
// daemon's configured version does not satisfy, logging one line per skipped
// plugin. When the daemon version is unconfigured (m.daemonVersion == "") or
// has no parseable numeric component (e.g. an unstamped "dev" build), the
// guard is a no-op: filtering out entries against a version that can't be
// compared would be worse than not filtering.
func (m *Manager) filterMinDaemonVersion(
	ctx context.Context, manifest map[string]PluginInfo,
) map[string]PluginInfo {
	if m.daemonVersion == "" || !hasNumericComponent(m.daemonVersion) {
		return manifest
	}
	filtered := make(map[string]PluginInfo, len(manifest))
	for gameID, info := range manifest {
		if info.MinDaemonVersion != "" && version.IsNewer(info.MinDaemonVersion, m.daemonVersion) {
			m.logger.InfoContext(ctx, "skipping plugin: requires newer daemon",
				slog.String("game_id", gameID),
				slog.String("min_daemon_version", info.MinDaemonVersion),
				slog.String("daemon_version", m.daemonVersion),
			)
			continue
		}
		filtered[gameID] = info
	}
	return filtered
}

// SetLocalDir configures a local directory override for plugin loading.
// Plugins found here are loaded directly instead of being downloaded.
func (m *Manager) SetLocalDir(dir string) {
	m.localDir = dir
}

// Manifests returns the plugin manifest, fetching it if not already cached.
func (m *Manager) Manifests(
	ctx context.Context,
) (map[string]PluginInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.manifest != nil {
		return m.manifest, nil
	}

	if err := m.refreshManifest(ctx); err != nil {
		return nil, err
	}
	return m.manifest, nil
}

// EnsurePlugin guarantees the plugin for gameID is loaded into the runner.
// It checks local dir, then cache, then downloads from registry.
func (m *Manager) EnsurePlugin(ctx context.Context, gameID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := validateGameID(gameID); err != nil {
		return fmt.Errorf("unknown plugin: %s: %w", gameID, err)
	}
	if path := m.localOverride(gameID); path != "" {
		return m.loadFromLocal(ctx, gameID, path, nil)
	}

	info, lookup, err := m.resolveManifestEntry(ctx, gameID)
	if err != nil {
		return err
	}
	if lookup == lookupFiltered {
		return fmt.Errorf("unknown plugin: %s", gameID)
	}
	if lookup == lookupAbsent {
		return m.loadCachedManifestFallback(ctx, gameID)
	}

	cached, readErr := m.cache.read(gameID)
	if readErr == nil && cached.Version == info.Version {
		if verifyErr := m.verifyPlugin(gameID, cached.wasm, cached.Signature, info.SHA256); verifyErr == nil {
			return m.loadPlugin(ctx, gameID, cached.wasm, cached.Signature, nil)
		} else if evictErr := m.evictFailedCache(ctx, gameID, verifyErr); evictErr != nil {
			return evictErr
		}
		cached = generation{}
	}

	_, err = m.install(ctx, gameID, info, cached)
	// On restart the registry may still offer a broken upgrade. Only the
	// readiness path may fall back, and only to a verified older generation.
	// Never use this for a gated, rolled back, or same-version manifest.
	if err != nil && ctx.Err() == nil && m.canRestore(gameID, cached, info) {
		m.logger.WarnContext(ctx, "upgrade failed, loading previous verified plugin",
			slog.String("game_id", gameID), slog.String("version", cached.Version), slog.Any("error", err))
		return m.loadPlugin(ctx, gameID, cached.wasm, cached.Signature, nil)
	}
	return err
}

func (m *Manager) canRestore(gameID string, cached generation, info PluginInfo) bool {
	return cached.Version != "" && version.IsNewer(info.Version, cached.Version) &&
		cached.SHA256 != info.SHA256 && m.verifyPlugin(gameID, cached.wasm, cached.Signature, cached.SHA256) == nil
}

func (m *Manager) localOverride(gameID string) string {
	if m.localDir != "" {
		path := filepath.Join(m.localDir, gameID, "parser.wasm")
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			return path
		}
	}
	return ""
}

// Activation describes a changed parser. Local overrides have no registry version.
type Activation struct {
	GameID  string
	Version string
}

// ActivateAvailable treats a notification only as a hint. Refresh the signed
// manifest under the same lock as selection and activation. An empty version
// means no binary changed, so callers must not invalidate saves or reset timers.
func (m *Manager) ActivateAvailable(ctx context.Context, gameID, announced string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := validateGameID(gameID); err != nil {
		return "", err
	}
	if err := m.refreshManifest(ctx); err != nil {
		return "", err
	}
	if m.localOverride(gameID) != "" {
		return "", nil
	}
	info, ok := m.manifest[gameID]
	if !ok || announced == "" || info.Version != announced {
		return "", fmt.Errorf("plugin %s version %q unavailable", gameID, announced)
	}
	cached, err := m.cache.read(gameID)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err == nil && !version.IsNewer(info.Version, cached.Version) {
		return "", nil
	}
	changed, err := m.install(ctx, gameID, info, cached)
	if err != nil || !changed {
		return "", err
	}
	return info.Version, nil
}

func (m *Manager) refreshManifest(ctx context.Context) error {
	if m.registry == nil {
		return fmt.Errorf("plugin registry not configured")
	}
	manifest, err := m.registry.FetchManifest(ctx)
	if err != nil {
		return fmt.Errorf("fetch manifest: %w", err)
	}
	m.rawManifest = manifest
	m.manifest = m.filterMinDaemonVersion(ctx, manifest)
	return nil
}

// CheckForUpdates checks local overrides first, then installed remote plugins.
func (m *Manager) CheckForUpdates(ctx context.Context) ([]Activation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var updated []Activation
	if m.localDir != "" {
		updated = m.checkLocalPlugins(ctx)
	}
	if m.registry == nil {
		return updated, nil
	}
	if err := m.refreshManifest(ctx); err != nil {
		return updated, err
	}

	for gameID, info := range m.manifest {
		if validateGameID(gameID) != nil || m.localOverride(gameID) != "" {
			continue
		}
		cached, err := m.cache.read(gameID)
		if err != nil || cached.Version == info.Version {
			continue // EnsurePlugin handles first install.
		}
		changed, err := m.install(ctx, gameID, info, cached)
		if err != nil {
			m.logger.ErrorContext(ctx, "plugin update failed",
				slog.String("game_id", gameID), slog.Any("error", err))
			continue
		}
		if changed {
			updated = append(updated, Activation{GameID: gameID, Version: info.Version})
		}
	}
	return updated, nil
}

// checkLocalPlugins scans localDir for plugin subdirectories and reloads
// any whose WASM file has changed since last load. Must be called with mu held.
func (m *Manager) checkLocalPlugins(ctx context.Context) []Activation {
	entries, err := os.ReadDir(m.localDir)
	if err != nil {
		m.logger.WarnContext(ctx, "failed to read local plugin dir",
			slog.String("path", m.localDir),
			slog.String("error", err.Error()),
		)
		return nil
	}

	var updated []Activation
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		gameID := entry.Name()
		wasmPath := filepath.Join(m.localDir, gameID, "parser.wasm")

		wasmBytes, readErr := os.ReadFile(filepath.Clean(wasmPath))
		if readErr != nil {
			continue // No parser.wasm in this subdir, skip.
		}

		hash := sha256.Sum256(wasmBytes)
		hashStr := fmt.Sprintf("%x", hash)

		if m.localHashes != nil && m.localHashes[gameID] == hashStr {
			continue // Unchanged.
		}

		if loadErr := m.loadFromLocal(ctx, gameID, wasmPath, wasmBytes); loadErr != nil {
			m.logger.ErrorContext(ctx, "failed to reload local plugin",
				slog.String("game_id", gameID),
				slog.String("error", loadErr.Error()),
			)
			continue
		}
		updated = append(updated, Activation{GameID: gameID})
	}
	return updated
}

type manifestLookup uint8

const (
	lookupFound manifestLookup = iota
	lookupFiltered
	lookupAbsent
)

func (m *Manager) resolveManifestEntry(
	ctx context.Context, gameID string,
) (PluginInfo, manifestLookup, error) {
	if m.manifest == nil {
		if err := m.refreshManifest(ctx); err != nil {
			return PluginInfo{}, lookupAbsent, err
		}
	}

	info, ok := m.manifest[gameID]
	if ok {
		return info, lookupFound, nil
	}

	// Game not in cached manifest — re-fetch in case a new plugin was
	// deployed after the daemon started.
	m.logger.InfoContext(ctx, "plugin not in cached manifest, re-fetching",
		slog.String("game_id", gameID),
	)
	if err := m.refreshManifest(ctx); err != nil {
		return PluginInfo{}, lookupAbsent, err
	}

	info, ok = m.manifest[gameID]
	if ok {
		return info, lookupFound, nil
	}
	if _, raw := m.rawManifest[gameID]; raw {
		return PluginInfo{}, lookupFiltered, nil
	}
	return PluginInfo{}, lookupAbsent, nil
}

func (m *Manager) loadCachedManifestFallback(ctx context.Context, gameID string) error {
	cached, readErr := m.cache.read(gameID)
	if readErr != nil {
		if !errors.Is(readErr, fs.ErrNotExist) {
			m.logger.WarnContext(ctx, "failed to read cached plugin missing from manifest",
				slog.String("game_id", gameID), slog.String("error", readErr.Error()))
		}
		return fmt.Errorf("unknown plugin: %s", gameID)
	}
	if verifyErr := m.verifyPlugin(gameID, cached.wasm, cached.Signature, cached.SHA256); verifyErr != nil {
		m.logger.WarnContext(ctx, "plugin missing from manifest; cached verification failed",
			slog.String("game_id", gameID), slog.String("error", verifyErr.Error()))
		return fmt.Errorf("unknown plugin: %s", gameID)
	}
	m.logger.WarnContext(ctx, "plugin missing from manifest; loading cached",
		slog.String("game_id", gameID), slog.String("version", cached.Version))
	return m.loadPlugin(ctx, gameID, cached.wasm, cached.Signature, nil)
}

func (m *Manager) evictFailedCache(ctx context.Context, gameID string, reason error) error {
	m.logger.WarnContext(ctx, "cached plugin failed verification; evicting and re-downloading",
		slog.String("game_id", gameID), slog.String("reason", reason.Error()))
	return m.cache.Evict(gameID)
}

// install is shared by first installs, readiness, periodic and pushed
// updates. A re-tag must pass the same verification and activation steps,
// but does not require a download or a rescan.
func (m *Manager) install(
	ctx context.Context, gameID string, info PluginInfo, cached generation,
) (bool, error) {
	// A matching sidecar is only a hint. Reuse requires verified bytes,
	// including for flat caches that predate sha256.txt. A damaged copy
	// can be repaired by a fresh verified download.
	retag := cached.Version != "" && (cached.SHA256 == "" || cached.SHA256 == info.SHA256) &&
		m.verifyPlugin(gameID, cached.wasm, cached.Signature, info.SHA256) == nil
	if !retag && version.IsNewer(cached.Version, info.Version) {
		return false, fmt.Errorf(
			"refusing plugin %s: manifest version %q is older than the cached version (anti-rollback)",
			gameID, info.Version,
		)
	}

	wasm, sig := cached.wasm, cached.Signature
	if !retag {
		var err error
		wasm, err = m.registry.Download(ctx, info.URL)
		if err != nil {
			return false, fmt.Errorf("download plugin %s: %w", gameID, err)
		}
		sig, err = m.registry.Download(ctx, info.URL+".sig")
		if err != nil {
			return false, fmt.Errorf("download plugin sig %s: %w", gameID, err)
		}
		if verifyErr := m.verifyPlugin(gameID, wasm, sig, info.SHA256); verifyErr != nil {
			return false, verifyErr
		}
	}
	stage, err := m.cache.stage(gameID, generation{info.Version, info.SHA256, sig, wasm})
	if err != nil {
		return false, err
	}
	defer stage.discard()
	if loadErr := m.loadPlugin(ctx, gameID, wasm, sig, stage.promote); loadErr != nil {
		return false, loadErr
	}
	return !retag, nil
}

func (m *Manager) verifyPlugin(
	gameID string, wasm, sig []byte, expectedHash string,
) error {
	// Verification is unconditional. A nil/invalid key makes signing.Verify
	// fail closed — it is never a skip (epic R3).
	if verifyErr := signing.Verify(m.publicKey, wasm, sig); verifyErr != nil {
		return fmt.Errorf(
			"verify plugin %s: %w", gameID, verifyErr,
		)
	}

	hash := sha256.Sum256(wasm)
	got := fmt.Sprintf("%x", hash)
	if got != expectedHash {
		return fmt.Errorf(
			"sha256 mismatch for %s: got %s, want %s",
			gameID, got, expectedHash,
		)
	}
	return nil
}

func (m *Manager) loadPlugin(
	ctx context.Context, gameID string, wasm, sig []byte, commit func() error,
) error {
	if err := m.loader.LoadPluginWithCommit(ctx, gameID, wasm, sig, commit); err != nil {
		return fmt.Errorf("load plugin %s: %w", gameID, err)
	}
	// A successful local load records its own hash below. A remote load
	// must not suppress a later reappearance of the same local override.
	delete(m.localHashes, gameID)
	return nil
}

// loadFromLocal loads a plugin from the local directory. When preReadWasm is
// non-nil, it is used directly instead of reading the file from disk (avoids
// a double read when the caller already read the file for hash comparison).
func (m *Manager) loadFromLocal(
	ctx context.Context, gameID, wasmPath string, preReadWasm []byte,
) error {
	wasm := preReadWasm
	if wasm == nil {
		var err error
		wasm, err = os.ReadFile(filepath.Clean(wasmPath))
		if err != nil {
			return fmt.Errorf("read local plugin %s: %w", gameID, err)
		}
	}

	sigPath := wasmPath + ".sig"
	sig, sigErr := os.ReadFile(filepath.Clean(sigPath))
	if sigErr != nil {
		if os.IsNotExist(sigErr) {
			// A local plugin without a signature is a hard error — there is
			// no unsigned execution path (finding 1.2 / R5). Sign dev builds
			// with cmd/savecraft-sign.
			return fmt.Errorf(
				"local plugin %s: missing required signature %s — sign it with cmd/savecraft-sign",
				gameID, sigPath,
			)
		}
		return fmt.Errorf("read local sig %s: %w", gameID, sigErr)
	}

	// Verification is unconditional; a nil/invalid key fails closed (epic R3).
	if verifyErr := signing.Verify(m.publicKey, wasm, sig); verifyErr != nil {
		return fmt.Errorf(
			"verify local plugin %s: %w", gameID, verifyErr,
		)
	}

	m.logger.InfoContext(
		ctx, "loading local plugin",
		slog.String("game_id", gameID),
		slog.String("path", wasmPath),
	)
	if loadErr := m.loadPlugin(ctx, gameID, wasm, sig, nil); loadErr != nil {
		return loadErr
	}

	// Track hash for change detection in CheckForUpdates.
	hash := sha256.Sum256(wasm)
	if m.localHashes == nil {
		m.localHashes = make(map[string]string)
	}
	m.localHashes[gameID] = fmt.Sprintf("%x", hash)
	return nil
}
