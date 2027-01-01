package pluginmgr

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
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
	active        map[string]PluginInfo // published only after the loader commits
	pending       map[string]bool       // retry failed readiness even without a committed cache
	migrations    map[string]bool       // active legacy parsers still missing a cached input contract
	localHashes   map[string]string     // SHA-256 of last-loaded local WASM per gameID
	logger        *slog.Logger
	daemonVersion string // set via WithDaemonVersion; "" disables the min_daemon_version guard
	mu            sync.Mutex
	// Writers hold mu for the transaction and viewMu only to publish
	// manifest or active changes. Readers never wait for a download.
	viewMu   sync.RWMutex
	releases Releases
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
		registry:   registry,
		active:     make(map[string]PluginInfo),
		pending:    make(map[string]bool),
		migrations: make(map[string]bool),
		cache:      cache,
		loader:     loader,
		publicKey:  publicKey,
		logger:     logger,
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

func sameParser(a, b PluginInfo) bool {
	return a.SHA256 == b.SHA256 && (a.Unit == unitDirectory) == (b.Unit == unitDirectory) &&
		(a.Unit != unitDirectory || slices.Equal(a.Members, b.Members) && slices.Equal(a.ExcludeDirs, b.ExcludeDirs))
}

const unitDirectory = "directory"

// A failed upgrade can leave readiness pending even after the registry
// returns to the active parser. Clear the retry without publishing again,
// since publication retires outstanding saves.
func (m *Manager) acceptActive(ctx context.Context, id string, info PluginInfo) bool {
	active, loaded := m.active[id]
	if !loaded || active.Version != info.Version || !sameParser(active, info) {
		return false
	}
	delete(m.pending, id)
	if m.migrations[id] {
		m.retryMigration(ctx, id, info)
	}
	return true
}

// Manifests returns the plugin manifest, fetching it if not already cached.
func (m *Manager) Manifests(
	ctx context.Context,
) (map[string]PluginInfo, error) {
	if view := m.manifestView(); view != nil {
		return view, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.manifest == nil {
		if err := m.refreshManifest(ctx); err != nil {
			return nil, err
		}
	}

	return m.manifestView(), nil
}

func (m *Manager) manifestView() map[string]PluginInfo {
	m.viewMu.RLock()
	defer m.viewMu.RUnlock()
	// The daemon uses these entries to decide whether to pass one file
	// or an entire directory to the parser. Keep the old contract until
	// its replacement commits. Never reintroduce filtered games.
	var snapshot map[string]PluginInfo
	for id, active := range m.active {
		offered, listed := m.rawManifest[id]
		_, allowed := m.manifest[id]
		if !listed || allowed && (offered.Version != active.Version || !sameParser(offered, active)) {
			if snapshot == nil {
				snapshot = make(map[string]PluginInfo, len(m.manifest)+1)
				maps.Copy(snapshot, m.manifest)
			}
			snapshot[id] = active
		}
	}
	if snapshot != nil {
		return snapshot
	}
	return m.manifest
}

// RetainedError reports an unsuccessful upgrade with a verified, usable
// previous parser. Callers can continue scanning but must report the failure.
type RetainedError struct {
	Version string
	cause   error
}

func (e *RetainedError) Error() string { return "plugin update failed, using version " + e.Version }
func (e *RetainedError) Unwrap() error { return e.cause }

// EnsurePlugin guarantees the plugin for gameID is loaded into the runner.
// A RetainedError indicates that the previous parser is ready instead.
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

	m.pending[gameID] = true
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

	if m.acceptActive(ctx, gameID, info) {
		return nil
	}
	cached, readErr := m.cache.read(gameID)
	if damage, ok := errors.AsType[*corruptPayloadError](readErr); ok {
		_, err = m.repairPayload(ctx, gameID, info, damage)
		return err
	}
	if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
		return readErr
	}
	if readErr == nil && cached.Version == info.Version {
		verifyErr := m.verifyPlugin(gameID, cached.wasm, cached.Signature, info.SHA256)
		if verifyErr == nil {
			return m.activateCached(ctx, gameID, info, cached)
		}
		m.reportFailedCache(ctx, gameID, verifyErr)
		// A replacement must pass verification and load before any cache
		// change. Never delete neighboring files to repair a generation.
		cached = generation{}
	}

	return m.installWithFallback(ctx, gameID, info, cached)
}

func (m *Manager) installWithFallback(ctx context.Context, gameID string, info PluginInfo, cached generation) error {
	_, err := m.install(ctx, gameID, info, cached)
	// On restart the registry may still offer a broken upgrade. Only the
	// readiness path may fall back, and only to a verified older generation.
	// Never use this for a gated, rolled back, or same-version manifest.
	if err != nil && ctx.Err() == nil && m.canRestore(gameID, cached, info) {
		m.logger.WarnContext(ctx, "upgrade failed, loading previous verified plugin",
			slog.String("game_id", gameID), slog.String("version", cached.Version), slog.Any("error", err))
		if restoreErr := m.restore(ctx, gameID, cached); restoreErr != nil {
			return errors.Join(err, restoreErr)
		}
		return &RetainedError{Version: cached.Version, cause: err}
	}
	return err
}

func (m *Manager) canRestore(gameID string, cached generation, info PluginInfo) bool {
	return cached.Version != "" && version.IsNewer(info.Version, cached.Version) &&
		m.verifyPlugin(gameID, cached.wasm, cached.Signature, cached.SHA256) == nil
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
// means the loaded parser and input contract stayed unchanged.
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
	// A delayed hint is harmless only when the refreshed, eligible offer
	// exactly matches the active version, bytes and input rules.
	if ok && hasNumericComponent(announced) && version.IsNewer(info.Version, announced) &&
		m.acceptActive(ctx, gameID, info) {
		return "", nil
	}
	if !ok || announced == "" || info.Version != announced {
		return "", fmt.Errorf("plugin %s version %q unavailable", gameID, announced)
	}
	changed, err := m.applyAnnouncement(ctx, gameID, info)
	if err != nil || !changed {
		return "", err
	}
	return info.Version, nil
}

func (m *Manager) applyAnnouncement(ctx context.Context, gameID string, info PluginInfo) (bool, error) {
	if m.acceptActive(ctx, gameID, info) {
		return false, nil
	}
	active, loaded := m.active[gameID]
	cached, err := m.cache.read(gameID)
	retry := cached.Version == info.Version && (m.pending[gameID] || loaded && !sameParser(active, info))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// Without an installed version, periodic checks need a retry marker.
		m.pending[gameID] = true
	case err != nil:
		return false, err
	case !retry && !version.IsNewer(info.Version, cached.Version):
		return false, nil
	}
	return m.applyUpdate(ctx, gameID, info, cached)
}

func (m *Manager) refreshManifest(ctx context.Context) error {
	if m.registry == nil {
		return fmt.Errorf("plugin registry not configured")
	}
	manifest, err := m.registry.FetchManifest(ctx)
	if err != nil {
		return fmt.Errorf("fetch manifest: %w", err)
	}
	filtered := m.filterMinDaemonVersion(ctx, manifest)
	m.viewMu.Lock()
	m.rawManifest = manifest
	m.manifest = filtered
	m.viewMu.Unlock()
	return nil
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
				slog.String("game_id", gameID), slog.Any("error", readErr))
		}
		return fmt.Errorf("unknown plugin: %s", gameID)
	}
	if verifyErr := m.verifyPlugin(gameID, cached.wasm, cached.Signature, cached.SHA256); verifyErr != nil {
		m.logger.WarnContext(ctx, "plugin missing from manifest; cached verification failed",
			slog.String("game_id", gameID), slog.Any("error", verifyErr))
		return fmt.Errorf("unknown plugin: %s", gameID)
	}
	m.logger.WarnContext(ctx, "plugin missing from manifest; loading cached",
		slog.String("game_id", gameID), slog.String("version", cached.Version))
	if err := m.restore(ctx, gameID, cached); err != nil {
		return err
	}
	delete(m.pending, gameID)
	return nil
}

func (m *Manager) reportFailedCache(ctx context.Context, gameID string, reason error) {
	m.logger.WarnContext(ctx, "cached plugin failed verification; re-downloading",
		slog.String("game_id", gameID), slog.Any("reason", reason))
}

func (m *Manager) repairPayload(
	ctx context.Context, gameID string, info PluginInfo, damage *corruptPayloadError,
) (bool, error) {
	m.reportFailedCache(ctx, gameID, damage)
	return m.install(ctx, gameID, info, generation{Version: damage.version})
}

func (m *Manager) canRetag(gameID string, cached generation, info PluginInfo) bool {
	// A matching sidecar is only a hint. Reuse requires verified bytes,
	// including for flat caches that predate sha256.txt. A damaged copy
	// can be repaired by a fresh verified download.
	return cached.Version != "" && (cached.SHA256 == "" || cached.SHA256 == info.SHA256) &&
		m.verifyPlugin(gameID, cached.wasm, cached.Signature, info.SHA256) == nil
}

// install is shared by first installs, readiness, periodic and pushed
// updates. A re-tag reuses verified bytes and skips rescanning an active parser.
func (m *Manager) install(
	ctx context.Context, gameID string, info PluginInfo, cached generation,
) (bool, error) {
	retag := m.canRetag(gameID, cached, info)
	if version.IsNewer(cached.Version, info.Version) || version.IsNewer(m.active[gameID].Version, info.Version) {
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
	next := generation{Version: info.Version, SHA256: info.SHA256, Signature: sig, wasm: wasm,
		Contract: contractFor(info), Manifest: info.proof}
	stage, err := m.cache.stage(gameID, next)
	if err != nil {
		return false, err
	}
	defer stage.discard()
	// A failed startup can leave a cached parser with no active module
	// or watcher. Its first successful load must start scanning even if
	// the registry only changed the version label.
	active, loaded := m.active[gameID]
	if loaded && sameParser(active, info) {
		if promoteErr := stage.promote(); promoteErr != nil {
			return false, promoteErr
		}
		m.setActive(gameID, &info)
		delete(m.pending, gameID)
		return false, nil
	}
	recovering := m.pending[gameID] || loaded
	if loadErr := m.activate(ctx, gameID, info, next, stage.promote); loadErr != nil {
		return false, loadErr
	}
	return !retag || recovering, nil
}

func contractFor(info PluginInfo) *inputContract {
	return &inputContract{Unit: info.Unit, Members: info.Members, ExcludeDirs: info.ExcludeDirs}
}

func (c *inputContract) matches(info PluginInfo) bool {
	return c.Unit == info.Unit && slices.Equal(c.Members, info.Members) && slices.Equal(c.ExcludeDirs, info.ExcludeDirs)
}

func (g generation) needsMigration(info PluginInfo) bool {
	return g.Contract == nil || g.Manifest == nil && info.proof != nil && g.Contract.matches(info)
}

// A verified legacy hit already has the current bytes on disk and the
// matching contract in the manifest. Persist that contract after activation
// so a read-only cache cannot block readiness. Replacing an existing
// contract still requires an atomic commit.
func (m *Manager) activateCached(ctx context.Context, id string, info PluginInfo, cached generation) error {
	contract := cached.Contract
	if cached.needsMigration(info) {
		if err := m.activate(ctx, id, info, cached, nil); err != nil {
			return err
		}
		m.persistMissingContract(ctx, id, info, cached)
		return nil
	}
	if cached.SHA256 == info.SHA256 && contract.matches(info) {
		return m.activate(ctx, id, info, cached, nil)
	}
	cached.SHA256, cached.Contract, cached.Manifest = info.SHA256, contractFor(info), info.proof
	stage, err := m.cache.stage(id, cached)
	if err != nil {
		return err
	}
	defer stage.discard()
	return m.activate(ctx, id, info, cached, stage.promote)
}

func (m *Manager) persistMissingContract(ctx context.Context, id string, info PluginInfo, cached generation) {
	cached.SHA256, cached.Contract, cached.Manifest = info.SHA256, contractFor(info), info.proof
	stage, err := m.cache.stage(id, cached)
	if err == nil {
		defer stage.discard()
		err = stage.promote()
	}
	if err != nil {
		m.migrations[id] = true
		m.logger.WarnContext(ctx, "plugin cache migration deferred", slog.String("game_id", id), slog.Any("error", err))
		return
	}
	delete(m.migrations, id)
}

// Re-read and verify on retry instead of keeping the WASM payload in memory.
// Never overwrite a replacement generation or republish the active module.
func (m *Manager) retryMigration(ctx context.Context, id string, info PluginInfo) {
	cached, err := m.cache.read(id)
	if err == nil {
		if cached.Version != info.Version || !cached.needsMigration(info) {
			delete(m.migrations, id)
			return
		}
		err = m.verifyPlugin(id, cached.wasm, cached.Signature, info.SHA256)
	}
	if err != nil {
		m.logger.WarnContext(
			ctx,
			"cannot retry plugin cache migration",
			slog.String("game_id", id),
			slog.Any("error", err),
		)
		return
	}
	m.persistMissingContract(ctx, id, info, cached)
}

type publicationKey struct{}

type publishFunc func(Activation, *PluginInfo, func() error) error

// WithBeforePublish lets the daemon order the commit and scan invalidation
// against save writes. The callback must invoke commit exactly once and
// return its error without invalidating anything on failure.
func WithBeforePublish(ctx context.Context, fn publishFunc) context.Context {
	return context.WithValue(ctx, publicationKey{}, fn)
}

func (m *Manager) setActive(id string, info *PluginInfo) {
	delete(m.migrations, id)
	m.viewMu.Lock()
	defer m.viewMu.Unlock()
	m.releases.publish(id, info)
	if info == nil {
		delete(m.active, id)
	} else {
		m.active[id] = *info
	}
}

func (m *Manager) publication(ctx context.Context, id string, info *PluginInfo, promote func() error) func() error {
	commit := func() error {
		if promote != nil {
			if err := promote(); err != nil {
				return err
			}
		}
		m.setActive(id, info)
		return nil
	}
	fn, ok := ctx.Value(publicationKey{}).(publishFunc)
	if !ok {
		return commit
	}
	a := Activation{GameID: id}
	if info != nil {
		a.Version = info.Version
	}
	return func() error { return fn(a, info, commit) }
}

func (m *Manager) activate(
	ctx context.Context,
	id string,
	info PluginInfo,
	next generation,
	commit func() error,
) error {
	commit = m.publication(ctx, id, &info, commit)
	if err := m.loadPlugin(ctx, id, next.wasm, next.Signature, commit); err != nil {
		return err
	}
	delete(m.pending, id)
	delete(m.localHashes, id)
	return nil
}

func (m *Manager) restore(ctx context.Context, id string, cached generation) error {
	if active, ok := m.active[id]; ok && active.Version == cached.Version && active.SHA256 == cached.SHA256 {
		return nil
	}
	// A WASM signature alone says nothing about the files the parser may
	// receive. Old caches need a matching live manifest before cold reuse.
	proof := cached.Manifest
	if cached.Contract == nil || proof == nil {
		return fmt.Errorf("cached plugin %s has no verified input contract", id)
	}
	entries, err := ParseSignedManifest(m.publicKey, proof.Body, proof.Signature)
	if err != nil {
		return err
	}
	entry, ok := m.filterMinDaemonVersion(ctx, entries)[id]
	if !ok || entry.Version != cached.Version || entry.SHA256 != cached.SHA256 || !cached.Contract.matches(entry) {
		return fmt.Errorf("cached plugin %s does not match its signed manifest", id)
	}
	// Only restore input selection, never discovery paths or download URLs.
	info := PluginInfo{restored: true, GameID: id, Version: entry.Version, SHA256: entry.SHA256,
		Unit: entry.Unit, Members: entry.Members, ExcludeDirs: entry.ExcludeDirs}
	return m.activate(ctx, id, info, cached, nil)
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

	// Recheck the signature on every readiness request, but keep the
	// current parser and its outstanding saves when the bytes match.
	hash := fmt.Sprintf("%x", sha256.Sum256(wasm))
	if m.localHashes[gameID] == hash {
		delete(m.pending, gameID)
		return nil
	}

	m.logger.InfoContext(
		ctx, "loading local plugin",
		slog.String("game_id", gameID),
		slog.String("path", wasmPath),
	)
	if loadErr := m.loadPlugin(ctx, gameID, wasm, sig, m.publication(ctx, gameID, nil, nil)); loadErr != nil {
		return loadErr
	}

	if m.localHashes == nil {
		m.localHashes = make(map[string]string)
	}
	delete(m.pending, gameID)
	m.localHashes[gameID] = hash
	return nil
}
