// Package daemon coordinates file watching, plugin execution, and server communication.
package daemon

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/wsconn"
)

const pluginUpdateInterval = 24 * time.Hour
const selfUpdateInterval = 6 * time.Hour
const heartbeatInterval = 30 * time.Second

// unknownSaveName is the identity substituted by resolveIdentity when a
// parse yields an empty saveName ("identity unknown") and no prior name has
// been seen for the file path.
const unknownSaveName = "Unknown Player"

// ErrPluginResultTooLarge identifies the runner line limit, separate from section data limits.
var ErrPluginResultTooLarge = errors.New("plugin result exceeds 2097152 byte limit (2 MiB)")

const pluginDownloadFailedMessage = "plugin download failed"

// unitDirectory is the PluginInfo.Unit value selecting directory-unit save
// semantics: each resolved default_paths directory is one save, whose
// Members are tar-archived together and dispatched as a single unit. Any
// other value (including the empty default) is the existing file-unit
// behavior — one save per matching file.
const unitDirectory = "directory"

// dirUnitTarFileMode is the POSIX file mode recorded for every member entry
// in a directory-unit's tar archive (see buildDirectoryUnitTar). Members are
// read-only save data; the mode is metadata the plugin never inspects.
const dirUnitTarFileMode = 0o644

const (
	pluginErrorTypeUnsupportedVersion = "unsupported_version"
	pluginErrorTypeCorruptFile        = "corrupt_file"
	pluginErrorTypeParseError         = "parse_error"
	// PluginErrorTypeResourceLimit is the plugin errorType for a well-formed
	// save that exceeds a size or memory cap (not corruption). Exported because
	// the runner synthesizes it when a plugin dies of an out-of-memory trap.
	PluginErrorTypeResourceLimit = "resource_limit"
)

// --- Domain types ---

// GameState is the structured output from parsing a save file.
type GameState struct {
	Identity Identity           `json:"identity"`
	Summary  string             `json:"summary"`
	Sections map[string]Section `json:"sections"`
}

// Identity identifies a specific save within a game.
type Identity struct {
	SaveName    string         `json:"saveName,omitempty"`
	GameID      string         `json:"gameId"`
	Extra       map[string]any `json:"extra,omitempty"`
	DisplayName string         `json:"displayName,omitempty"`
}

// Section is a named block of game state data.
// Data must be a JSON object (not an array or scalar).
type Section struct {
	Description string         `json:"description"`
	Data        jsontext.Value `json:"data"`
}

// PluginError is returned when a WASM plugin fails to parse a save file.
type PluginError struct {
	Type       string `json:"errorType"`
	Message    string `json:"message"`
	ByteOffset int64  `json:"byteOffset,omitempty"`
}

func (e *PluginError) Error() string { return e.Message }

// --- Events and results ---

// FileEvent represents a filesystem change notification.
// Native watcher events carry only a path and operation. Data supports
// callers already holding a payload and is never placed in the work queue.
type FileEvent struct {
	Path string
	Op   FileOp
	Data []byte
}

// FileOp describes the type of filesystem operation.
type FileOp int

// File operation constants.
const (
	FileCreate FileOp = iota
	FileModify
	FileRemove
)

// --- Configuration ---

// Config holds all daemon configuration.
type Config struct {
	Health         *ProcessHealth `json:"-"`
	ConfigDir      string         `json:"-"`
	ServerURL      string
	AuthToken      string `json:"-"`
	SourceID       string
	SourceUUID     string
	Version        string
	BinaryPath     string
	TrayBinaryPath string
	Games          map[string]GameConfig
}

// GameConfig holds per-game configuration.
type GameConfig struct {
	SavePath       string   `json:"savePath"`
	FileExtensions []string `json:"fileExtensions"`
	FilePatterns   []string `json:"filePatterns,omitempty"`
	ExcludeDirs    []string `json:"excludeDirs,omitempty"`
	ExcludeSaves   []string `json:"excludeSaves,omitempty"`
	Enabled        bool     `json:"enabled"`
}

// --- Interfaces ---

// Watcher watches directories for file changes.
type Watcher interface {
	Add(path string) error
	// AddDirectoryUnit recursively watches root and every non-excluded
	// subdirectory beneath it, for directory-unit save plugins. Unlike Add,
	// every member change beneath root is coalesced into a single FileEvent
	// addressed to root itself, once the directory quiesces.
	AddDirectoryUnit(root string, excludeDirs []string) error
	Remove(path string) error
	Events() <-chan FileEvent
	Close() error
}

// Runner runs a WASM plugin to parse save file bytes.
type Runner interface {
	Run(
		ctx context.Context,
		gameID string,
		fileName string,
		saveBytes []byte,
		onStatus func(string),
	) (*GameState, error)
}

// WSClient handles WebSocket communication with the server.
type WSClient interface {
	Start(ctx context.Context)
	Send(msg []byte) error
	Messages() <-chan wsconn.Frame
	Connected() <-chan struct{}
	ForceReconnect()
	Close() error
	IsConnected() bool
}

// FS abstracts filesystem operations for testability.
type FS interface {
	Stat(path string) (fs.FileInfo, error)
	ReadDir(path string) ([]fs.DirEntry, error)
	ReadSave(ctx context.Context, path string, dst []byte, allowed func(string) bool) error
	// EvalSymlinks resolves symlinks in path (like filepath.EvalSymlinks).
	// Used by the save-path allowlist so a symlinked save dir cannot escape
	// the allowed roots.
	EvalSymlinks(path string) (string, error)
}

// PluginManager handles plugin download, verification, caching, and loading.
type PluginManager interface {
	EnsurePlugin(ctx context.Context, gameID string) error
	CheckForUpdates(ctx context.Context) ([]pluginmgr.Activation, error)
	ActivateAvailable(ctx context.Context, gameID, announced string) (string, error)
	Manifests(ctx context.Context) (map[string]pluginmgr.PluginInfo, error)
}

// Updater checks for and applies daemon self-updates.
type Updater interface {
	Check(ctx context.Context, currentVersion, platform string) (*CheckResult, error)
	CheckVersion(ctx context.Context, currentVersion, platform, target string) (*CheckResult, error)
	Apply(ctx context.Context, info *UpdateInfo, binaryPath string) error
}

// UpdateInfo describes an available update for a single binary.
type UpdateInfo struct {
	Version      string `json:"version,omitempty"`
	URL          string `json:"url"`
	SignatureURL string `json:"signatureUrl"`
	SHA256       string `json:"sha256"`
}

// CheckResult holds the result of checking for updates.
// Either component may be absent.
type CheckResult struct {
	trayFailure *TrayCheckError
	retryTarget string // Empty rechecks stable after a failed tray check.
	Daemon      *UpdateInfo
	Tray        *UpdateInfo
}

// DiscoveredGame represents a game whose save directory was found on disk.
type DiscoveredGame struct {
	GameID         string   `json:"gameId"`
	Name           string   `json:"name"`
	Path           string   `json:"path"`
	FileCount      int      `json:"fileCount"`
	FileExtensions []string `json:"fileExtensions"`
	FilePatterns   []string `json:"filePatterns,omitempty"`
	ExcludeDirs    []string `json:"excludeDirs,omitempty"`
}

// --- Daemon ---

// LinkCallbacks lets the boot flow receive link state changes from the daemon.
type LinkCallbacks struct {
	// OnReady runs after local initialization, before processing any server messages.
	OnReady    func()
	OnPending  func()
	OnLinked   func()
	OnLinkCode func(code string, expiresAt time.Time)
}

// Daemon coordinates file watching, plugin execution, and server communication.
type Daemon struct {
	compressionMu  sync.Mutex
	deliveryFrames frameCompressor
	controlFrames  frameCompressor
	controlMu      sync.Mutex
	health         *ProcessHealth
	observesDials  bool
	trayProbe      chan struct{}
	cfg            Config
	fs             FS
	watcher        Watcher
	runner         Runner
	ws             WSClient
	plugins        PluginManager
	updater        Updater
	log            *slog.Logger

	// exitFunc is called after a successful self-update to terminate
	// the daemon loop via its shutdown callback.
	exitFunc       func(int)
	gracefulUpdate bool

	// restartFunc is called before exitFunc to spawn the new daemon binary.
	// The replacement waits for the old listener and instance lock to close.
	// Defaults to a no-op; set by the boot flow in cmd/savecraftd.
	restartFunc func(daemonPath, trayPath string) error
	readyFunc   func() error

	// Serialize API and event-loop activations through generation changes
	// and reporting, so an older result cannot follow a newer one.
	pluginGate     chan struct{}
	pluginQueue    *pluginQueue
	discoveryQueue *pluginQueue
	paths          []*pathCommand
	cancelPath     context.CancelFunc
	prepared       chan func(context.Context) // worker completions committed on the control loop
	readiness      pluginEnrollment           // owned by the control loop
	pluginContexts pluginUpdateContexts
	stopPlugins    context.CancelFunc

	// mu protects watchedDirs, cfg.Games, and link state from concurrent access.
	mu                sync.RWMutex
	pluginGenerations map[string]uint64
	unready           map[string]bool

	// Each native root can serve several games with disjoint save filters.
	watchedDirs map[string]map[string]bool
	monitoring  map[string]monitorState
	scanMu      sync.Mutex
	sweeps      *scanQueue
	work        *fileQueue

	// configDir is the directory for persisting config cache.
	// Defaults to os.UserConfigDir()/savecraft; empty disables caching.
	configDir    string
	cachedSource string // last successful cache write for the current enrollment

	// allowedSaveRoots is the locally-computed allowlist of directory roots
	// the daemon may read/enumerate for saves. The server is trusted for
	// config, but this is defense-in-depth: a compromised server cannot turn
	// TestPath/SavePath into an arbitrary local-file read or home-dir
	// enumeration primitive (finding 4.3 / R12). Computed at New() from the
	// user's home plus a small per-OS set of known game/save roots; the
	// server may select paths WITHIN these roots, never outside them.
	// Overridable in tests.
	allowedSaveRoots []string

	startTime time.Time

	// Link state: the daemon starts with unknown link state. The server
	// pushes SourceLinked (if linked) or RefreshLinkCodeResult (if not)
	// after the daemon sends SourceOnline.
	linked     bool
	linkSocket uint64
	linkCode   string
	linkExpiry time.Time
	linkCB     LinkCallbacks

	// Reconnect clears authorization to unlink until fresh confirmation.
	// Keep the delivery baseline until the source changes account state.
	sessionLinked bool
	sessionUser   string // In memory only. Legacy confirmations omit the account ID.
	// A re-pair can retire unresolved configurations without replacing the socket.
	enrollmentGeneration uint64

	// A source-scoped cache can restore monitoring before the account is
	// known. Delivery waits for a fresh enrollment after an account change.
	linkPending      bool
	configPending    bool
	configQueued     bool // A linked account is replacing its confirmed configuration.
	configBeforeLink bool
	deferredScan     bool

	// Only an explicit re-pair has a waiter. Signal state changes without
	// retaining a second copy of a code that can outlive confirmation.
	pendingLinkCode chan struct{}
	// Outlives the HTTP waiter if repair times out. Ignore confirmations
	// from the old account until a code arrives or we announce again.
	awaitingUnlink bool
	reconnecting   atomic.Bool

	// pluginUpdateResetCh signals the event loop to reset the plugin update ticker.
	// Sent by UpdatePlugins (local API callback) and handlePluginAvailable.
	pluginUpdateResetCh chan struct{}

	// pluginReloadCh receives game IDs from the PluginWatcher when a local
	// plugin WASM file changes on disk. Nil when local plugin dir is not set.
	pluginReloadCh <-chan string

	// Delivery state is protected by mu. Only confirmed snapshots are
	// eligible for input deduplication and section deltas.
	lastPushedSectionHashes map[gamePath]*sectionHashCache
	// Retain one validated conversion, never one full payload per path.
	convertedFor      *sectionHashCache
	convertedSections map[string]convertedSection
	scans             map[gamePath]*saveScan
	pending           map[gamePath]*pendingSave
	attempts          map[string]*pendingSave
	owners            map[saveKey]*saveScan
	lastSnapshot      map[saveKey]int64
	revisions         map[string]cachedRevision
	retiredMillis     int64 // keep ordering across invalidations without retaining historical identities
	ownedSave         map[gamePath]saveKey
	removedSaves      map[saveKey]string // rejected basename, for config exclusions
	sequence          uint64
	pushMu            sync.Mutex
	writing           chan struct{} // closed after the admitted scan write returns
	publishing        string        // game whose cache promotion currently fences scan writes
	now               func() time.Time

	// lastKnownSaveNames caches the most recently observed non-empty save
	// identity name for each game and file path. The plugin
	// contract treats an empty identity.saveName as "identity unknown" (for
	// example a boot-only MTGA Player.log with no login event yet), not as
	// "no identity" — every real save, including game-scoped saves like a
	// D2R shared stash, carries a non-empty conventional name. resolveIdentity
	// substitutes the last-known name for the path so a boot-only re-parse
	// updates the same logical save instead of
	// forking a new save under the "Unknown Player" fallback. Only names
	// produced by a parse's own saveName are recorded here — a substituted
	// or fallback name must never overwrite a real remembered name.
	lastKnownSaveNames map[gamePath]string

	// parseFailures remembers failures that were successfully delivered, keyed
	// by game and path, so unchanged failures do not repeat on rescans.
	parseFailures map[gamePath]parseFailure

	// regexPatterns caches compiled file-pattern regular expressions.
	regexPatterns regexPatternCache

	// hasAnnounced is set after the first announceOnline completes.
	// On subsequent calls (reconnects), discovery and scan messages are
	// suppressed when nothing has changed.
	hasAnnounced  bool
	discoverySent bool // owned by the discovery worker

	// Pending components and the most recent failure are protected by mu.
	pendingUpdate *CheckResult
	updateFailure string
	update        updateFlight
	trayChecked   bool
	recentUpdates []updateAttempt
	recovered     UpdateRecovery
	handoff       UpdateRecovery
	retryAfter    time.Time
	retryVersion  string

	// autoApplyTimer fires after the grace period to auto-apply a pending
	// update if the user hasn't manually restarted. Nil when no update pending.
	autoApplyTimer *time.Timer

	// powerResumeCh receives a signal when the OS resumes from sleep/hibernate.
	// On Windows, this is wired to WM_POWERBROADCAST; nil on other platforms.
	powerResumeCh <-chan struct{}
}

type parseFailure struct {
	gameID      string
	contentHash [32]byte
	errorType   pb.ParseErrorType
	messageHash [32]byte
}

type regexPatternCache struct {
	patterns sync.Map // map[string]*cachedRegexPattern
}

type cachedRegexPattern struct {
	once sync.Once
	re   *regexp.Regexp
}

func (c *regexPatternCache) matches(pattern, name string) bool {
	entry := &cachedRegexPattern{}
	cached, _ := c.patterns.LoadOrStore(pattern, entry)
	entry, ok := cached.(*cachedRegexPattern)
	if !ok {
		return false
	}
	entry.once.Do(func() {
		compiled, err := regexp.Compile(strings.TrimPrefix(pattern, "regex:"))
		if err != nil {
			slog.Default().Warn("invalid regex file pattern")
			return
		}
		entry.re = compiled
	})
	return entry.re != nil && entry.re.MatchString(name)
}

// New creates a Daemon with the given dependencies.
// A nil logger is replaced with a no-op logger.
func New(
	cfg Config,
	fsys FS,
	watcher Watcher,
	runner Runner,
	ws WSClient,
	plugins PluginManager,
	updater Updater,
	log *slog.Logger,
) *Daemon {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	} else {
		log = slog.New(localapi.NewDiagnosticHandler(log.Handler(), cfg.Version))
	}
	if cfg.ConfigDir == "" {
		cfg.ConfigDir = defaultConfigDir()
	}
	pluginContexts, stopPlugins := newPluginUpdateContexts()
	health := cfg.Health
	if health == nil {
		health = NewProcessHealth()
	}
	return &Daemon{
		health:                  health,
		trayProbe:               make(chan struct{}, 1),
		pluginContexts:          pluginContexts,
		stopPlugins:             stopPlugins,
		pluginGate:              make(chan struct{}, 1),
		cfg:                     cfg,
		fs:                      fsys,
		watcher:                 watcher,
		runner:                  runner,
		ws:                      ws,
		plugins:                 plugins,
		updater:                 updater,
		log:                     log,
		exitFunc:                func(int) {},
		restartFunc:             func(string, string) error { return nil },
		watchedDirs:             make(map[string]map[string]bool),
		monitoring:              make(map[string]monitorState),
		allowedSaveRoots:        defaultSaveRoots(),
		configDir:               cfg.ConfigDir,
		pluginUpdateResetCh:     make(chan struct{}, 1),
		lastPushedSectionHashes: make(map[gamePath]*sectionHashCache),
		lastKnownSaveNames:      make(map[gamePath]string),
		parseFailures:           make(map[gamePath]parseFailure),
		pluginGenerations:       make(map[string]uint64),
		unready:                 make(map[string]bool),
		scans:                   make(map[gamePath]*saveScan),
		pending:                 make(map[gamePath]*pendingSave),
		attempts:                make(map[string]*pendingSave),
		owners:                  make(map[saveKey]*saveScan),
		lastSnapshot:            make(map[saveKey]int64),
		revisions:               loadRevisions(cfg),
		ownedSave:               make(map[gamePath]saveKey),
		removedSaves:            make(map[saveKey]string),
		now:                     time.Now,
	}
}

// SetPluginReloadCh sets the channel that receives game IDs when a local
// plugin WASM file changes on disk. The daemon will reload the plugin and
// re-parse tracked saves for the game.
func (d *Daemon) SetPluginReloadCh(ch <-chan string) {
	d.pluginReloadCh = ch
}

// SetPowerResumeCh sets the channel that signals OS resume from sleep/hibernate.
// On resume, the daemon forces an immediate WebSocket reconnect.
func (d *Daemon) SetPowerResumeCh(ch <-chan struct{}) {
	d.powerResumeCh = ch
}

// UpdatePlugins triggers an immediate plugin update check and returns
// the list of updated game IDs. Only a changed parser resets the periodic timer.
// Called by the local API endpoint handler.
func (d *Daemon) UpdatePlugins(ctx context.Context) ([]string, error) {
	ctx, activationCtx, cancel := d.pluginContexts(ctx)
	defer cancel()
	if !d.acquirePlugins(ctx) {
		return nil, fmt.Errorf("waiting for plugin updates: %w", ctx.Err())
	}
	defer d.releasePlugins()
	if d.plugins == nil {
		return nil, fmt.Errorf("plugin manager not configured")
	}

	txn, published := d.pluginTransaction(ctx)
	updated, err := d.checkEnrolledPlugins(txn, activationCtx)
	var gameIDs []string
	for _, update := range updated {
		d.pluginActivated(activationCtx, update, published)
		gameIDs = append(gameIDs, update.GameID)
	}
	if len(updated) != 0 {
		d.resetPluginTimer()
	}
	if err != nil {
		d.reportPluginFailures(ctx, err)
		return gameIDs, err
	}
	return gameIDs, nil
}

func (d *Daemon) resetPluginTimer() {
	select {
	case d.pluginUpdateResetCh <- struct{}{}:
	default:
	}
}

// pluginUnitInfo returns gameID's plugin manifest entry, carrying the
// directory-unit fields (Unit, Members) alongside everything else. ok is
// false when no plugin manager is configured, the manifest is unavailable,
// or the game is unknown to it — callers must treat that identically to a
// file-unit plugin, so directory-unit behavior never regresses a file-unit
// plugin when the manifest can't be consulted.
func (d *Daemon) pluginUnitInfo(ctx context.Context, gameID string) (pluginmgr.PluginInfo, bool) {
	if d.plugins == nil {
		return pluginmgr.PluginInfo{}, false
	}
	manifests, err := d.plugins.Manifests(ctx)
	if err != nil {
		return pluginmgr.PluginInfo{}, false
	}
	info, ok := manifests[gameID]
	return info, ok
}

// SetLinkCallbacks registers callbacks for link state changes.
// Must be called before Run.
func (d *Daemon) SetLinkCallbacks(cb LinkCallbacks) {
	d.linkCB = cb
}

// SetInitialLinkCode sets the initial link code from registration.
// Called by the boot flow for newly registered sources.
func (d *Daemon) SetInitialLinkCode(code string, expiresAt time.Time) {
	d.linkCode = code
	d.linkExpiry = expiresAt
}

// Keep recovery off the request path and coalesce overlapping reconnects.
func (d *Daemon) reconnect() {
	if !d.reconnecting.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer d.reconnecting.Store(false)
		d.ws.ForceReconnect()
	}()
}

func (d *Daemon) connected() bool {
	return !d.reconnecting.Load() && d.ws.IsConnected()
}

// RequestUnlink sends UnlinkSource over WS and blocks until the server
// responds with a new link code. Used by the repair endpoint.
func (d *Daemon) RequestUnlink(ctx context.Context) (string, time.Time, error) {
	if !d.connected() {
		return "", time.Time{}, errors.New("offline — reconnect before changing accounts")
	}
	if err := ctx.Err(); err != nil {
		return "", time.Time{}, fmt.Errorf("request account change: %w", err)
	}
	d.lockDelivery()
	if err := ctx.Err(); err != nil {
		d.mu.Unlock()
		return "", time.Time{}, fmt.Errorf("request account change: %w", err)
	}
	if !d.linked || d.linkSocket != d.socketSession() || d.pendingLinkCode != nil {
		d.mu.Unlock()
		return "", time.Time{}, errors.New("wait for account confirmation before changing accounts")
	}
	// Only the socket that confirmed this account may receive the unlink.
	ctx = context.WithValue(ctx, commandSession{}, d.linkSocket)
	done := make(chan struct{})
	d.pendingLinkCode = done
	d.enrollmentGeneration++
	d.resetSession()
	d.sessionLinked, d.sessionUser = false, ""
	d.awaitingUnlink = true
	d.awaitConfirmation()
	d.mu.Unlock()

	err := d.sendMessageReturningError(
		ctx,
		&pb.Message{Payload: &pb.Message_UnlinkSource{UnlinkSource: &pb.UnlinkSource{}}},
	)
	if err == nil {
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-done:
		}
	}
	d.mu.Lock()
	d.pendingLinkCode = nil
	code, expiry := d.linkCode, d.linkExpiry
	d.mu.Unlock()
	if err != nil {
		// The request may have reached the server. Ask for authoritative
		// state on reconnect without ever replaying an unlink.
		d.reconnect()
		return "", time.Time{}, fmt.Errorf("unlink: %w", err)
	}
	if code == "" || !expiry.After(time.Now()) {
		d.reconnect()
		return "", time.Time{}, errors.New("no active re-pair code")
	}
	return code, expiry, nil
}

// Messages and Connected can arrive in either order. Enter the socket's
// pending state once, before accepting its first response. A later Connected
// for that same socket must not undo confirmation.
func (d *Daemon) beginLinkSession(session uint64, announced bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.beginLinkSessionLocked(session, announced)
}

func (d *Daemon) beginLinkSessionLocked(session uint64, announced bool) {
	if d.linkSocket == session && (session != 0 || !announced) {
		return
	}
	d.linkPending = d.linkPending || d.sessionLinked || d.awaitingUnlink || !d.linkExpiry.IsZero()
	// A config received without its account response cannot authorize the
	// next socket, even if that socket confirms the previous account.
	d.configPending = d.waitingForConfig() || d.configBeforeLink
	d.configQueued = false
	d.configBeforeLink = false
	d.linkSocket = session
	d.awaitingUnlink = false
	d.awaitConfirmation()
}

// awaitConfirmation requires d.mu. Only a fresh SourceLinked can authorize
// another account change. Keep any active registration code until confirmation.
func (d *Daemon) awaitConfirmation() {
	if !d.linked {
		return
	}
	d.linked = false
	if d.linkCB.OnPending != nil {
		d.linkCB.OnPending()
	}
}

// wakeRepair requires d.mu.
func (d *Daemon) wakeRepair() {
	if d.pendingLinkCode != nil {
		select {
		case <-d.pendingLinkCode:
		default:
			close(d.pendingLinkCode)
		}
	}
}

func (d *Daemon) loadCachedConfig(ctx context.Context) {
	if len(d.cfg.Games) > 0 {
		return
	}
	// Even on a cache miss the first config can precede account confirmation.
	cached := loadConfigCache(d.configDir, d.cfg.SourceUUID)
	if cached != nil {
		d.cachedSource = d.cfg.SourceUUID
		// The allowed roots or symlink targets may have changed since the last run.
		for id, game := range cached {
			if !game.Enabled {
				cached[id] = GameConfig{}
				continue
			}
			if !d.saveRootAllowed(game.SavePath) {
				delete(cached, id)
				d.cachedSource = ""
			}
		}
		d.log.InfoContext(ctx, "loaded config from cache", slog.Int("game_count", len(cached)))
	}
	d.mu.Lock()
	if cached != nil {
		d.cfg.Games = cached
	}
	d.linkPending, d.configPending = true, true
	d.mu.Unlock()
}

// Run connects to the server and enters the main event loop.
// It blocks until ctx is canceled.
func (d *Daemon) Run(ctx context.Context) (runErr error) {
	stop := context.AfterFunc(ctx, d.stopPlugins)
	defer stop()
	defer d.stopPlugins()
	d.mu.Lock()
	d.startTime = time.Now()
	d.mu.Unlock()
	d.loadCachedConfig(ctx)

	d.log.InfoContext(ctx, "daemon starting",
		slog.String("source_id", d.cfg.SourceID),
		slog.String("version", d.cfg.Version),
		slog.Int("game_count", len(d.cfg.Games)),
	)

	// Start the connection in the background. Establishing it is not a
	// precondition for running: a transient failure (DNS not ready at boot,
	// server unreachable) is retried in-process and never fatal. The daemon
	// announces online — and re-announces — whenever a connection is
	// established, via the Connected() signal in the event loop below.
	d.startSocket(ctx)
	defer func() {
		if closeErr := d.ws.Close(); closeErr != nil && runErr == nil {
			runErr = fmt.Errorf("ws close: %w", closeErr)
		}
	}()

	if d.readyFunc != nil {
		if err := d.readyFunc(); err != nil {
			return fmt.Errorf("startup readiness: %w", err)
		}
	}
	if ctx.Err() == nil && d.linkCB.OnReady != nil {
		d.linkCB.OnReady()
	}
	return d.eventLoop(ctx)
}

type eventLoopState struct {
	*Daemon
	failures               <-chan error
	updateTicker           *time.Ticker
	updateCh, selfUpdateCh <-chan time.Time
	retryTicker            *time.Ticker
	announced              uint64
}

func (d *Daemon) eventLoop(ctx context.Context) error {
	// Always create the plugin update ticker — the reset channel may fire
	// even when plugins are nil (the handler guards against that).
	loop := eventLoopState{Daemon: d, updateTicker: time.NewTicker(pluginUpdateInterval)}
	defer loop.updateTicker.Stop()
	if d.plugins != nil {
		loop.updateCh = loop.updateTicker.C
	}
	if d.updater != nil {
		selfUpdateTicker := time.NewTicker(selfUpdateInterval)
		loop.selfUpdateCh = selfUpdateTicker.C
		defer selfUpdateTicker.Stop()
		d.checkOwnTray(ctx, true)
	}

	d.prepared = make(chan func(context.Context))
	d.pluginQueue = startPluginWorker(ctx)
	// Discovery can block in filesystem calls. Keep one coalescing worker
	// separate from readiness and let it exit after shutdown like sweeps.
	d.discoveryQueue = startPluginWorker(ctx)
	worker := d.startFileWorker(ctx)
	d.startSweeps(ctx)
	if source, ok := d.watcher.(interface{ Errors() <-chan error }); ok {
		loop.failures = source.Errors()
	}
	loop.retryTicker = time.NewTicker(time.Second)
	defer loop.retryTicker.Stop()
	go d.heartbeat(ctx)
	d.startTrayProbe(ctx)

	loop.dispatch(ctx, d.pluginQueue)
	<-d.pluginQueue.done
	<-worker.done
	d.waitForUpdates()
	d.sendShutdown(ctx)
	return nil
}

func (d *eventLoopState) dispatch(ctx context.Context, plugins *pluginQueue) {
	for {
		select {
		case <-ctx.Done():
			return
		case err, open := <-d.failures:
			d.watchResult(ctx, err, open)
		case ev := <-d.watcher.Events():
			d.handleFileEvent(ctx, ev)
		case frame := <-d.ws.Messages():
			d.receive(ctx, frame)
		case finish := <-d.prepared:
			finish(ctx)
		case gameID := <-d.pluginReloadCh:
			plugins.enqueue(pluginJob{"reload", gameID}, func() { d.handlePluginReload(ctx, gameID) })
		case <-d.updateCh:
			plugins.enqueue(pluginJob{kind: "poll"}, func() { d.checkPluginUpdates(ctx) })
		case <-d.selfUpdateCh:
			d.startCheck(ctx, nil)
			d.checkOwnTray(ctx, true)
		case <-d.retryTicker.C:
			d.retrySaves(ctx)
		case <-d.pluginUpdateResetCh:
			d.updateTicker.Reset(pluginUpdateInterval)
		case <-d.ws.Connected():
			d.connected(ctx)
		case <-d.powerResumeCh:
			d.log.InfoContext(ctx, "power resume detected, forcing websocket reconnect")
			d.reconnect()
		}
	}
}

func (d *eventLoopState) watchResult(ctx context.Context, err error, open bool) {
	if !open {
		d.failures = nil
		return
	}
	d.watchFailure(ctx, err)
}

// Connected and Messages can both be ready. Announce a socket once,
// before accepting its first command, whichever case wins the select.
func (d *eventLoopState) announce(ctx context.Context, session uint64) {
	if session != 0 && session == d.announced {
		return
	}
	d.announced = session
	d.announceOnline(ctx)
	d.checkOwnTray(ctx, false)
}

func (d *eventLoopState) connected(ctx context.Context) {
	if socket, ok := d.ws.(interface{ Session() uint64 }); !ok {
		d.announce(ctx, 0)
	} else if session := socket.Session(); session != 0 {
		d.announce(ctx, session)
	}
}

func (d *eventLoopState) receive(ctx context.Context, frame wsconn.Frame) {
	if frame.Session != d.socketSession() {
		return
	}
	if frame.Session != 0 {
		d.announce(ctx, frame.Session)
	}
	d.handleFrame(ctx, frame)
}

// announceOnline sends the sourceOnline event and full game state.
// Called on initial connect and after each reconnect.
func (d *Daemon) announceOnline(ctx context.Context) {
	if !d.observesDials {
		d.health.connection(wsconn.DialConnected)
	}
	d.health.authenticated()
	reconnect := d.hasAnnounced
	d.retirePaths()
	session := d.socketSession()
	ctx = context.WithValue(ctx, commandSession{}, session)
	d.resetPending("")
	d.beginLinkSession(session, reconnect)

	hostname, err := os.Hostname()
	if err != nil {
		d.log.WarnContext(ctx, "failed to get hostname", slog.Any("error", err))
	}
	d.sendMessage(ctx, &pb.Message{Payload: &pb.Message_SourceOnline{SourceOnline: &pb.SourceOnline{
		Version:   d.cfg.Version,
		Platform:  runtime.GOOS + "-" + runtime.GOARCH,
		Os:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		Hostname:  hostname,
		Device:    DetectDevice(),
		Timestamp: timestamppb.Now(),
	}}})

	if !reconnect {
		d.reportRecoveredStart(ctx)
	}
	d.requestDiscovery(ctx, true)
	d.prepareEnrollment(ctx, session, nil, nil, reconnect)
	d.hasAnnounced = true
}

func (d *Daemon) checkPluginUpdates(ctx context.Context) {
	if !d.acquirePlugins(ctx) {
		return
	}
	defer d.releasePlugins()
	txn, published := d.pluginTransaction(ctx)
	updated, err := d.checkEnrolledPlugins(txn, ctx)
	for _, update := range updated {
		d.log.InfoContext(ctx, "plugin updated", slog.String("game_id", update.GameID),
			slog.String("version", update.Version))
		d.pluginActivated(ctx, update, published)
	}
	if err != nil {
		d.reportPluginFailures(ctx, err)
	}
}

// handlePluginReload is called when the PluginWatcher detects a local WASM
// file change. It reloads the plugin via EnsurePlugin (which re-reads from
// the local dir) and re-parses all tracked saves for the game.
func (d *Daemon) handlePluginReload(ctx context.Context, gameID string) {
	if !d.acquirePlugins(ctx) {
		return
	}
	defer d.releasePlugins()
	d.log.InfoContext(ctx, "local plugin changed, reloading",
		slog.String("game_id", gameID),
	)

	txn, published := d.pluginTransaction(ctx)
	if !d.loadPlugin(txn, gameID, false) {
		return
	}

	d.pluginActivated(ctx, pluginmgr.Activation{GameID: gameID}, published)
}

// ensurePluginReady downloads/verifies the plugin for gameID if a
// PluginManager is configured. Returns true if the plugin is ready.
func (d *Daemon) ensurePluginReady(ctx context.Context, gameID string) bool {
	if !d.acquirePlugins(ctx) {
		return false
	}
	defer d.releasePlugins()
	txn, published := d.pluginTransaction(ctx)
	ready := d.loadPlugin(txn, gameID, true)
	if update, changed := published[gameID]; changed {
		d.announcePlugin(ctx, update)
		d.resetPluginTimer()
	}
	return ready
}

// Caller holds pluginGate. A retained parser is ready to scan but
// cannot satisfy a request to reload the rejected upgrade.
func (d *Daemon) loadPlugin(ctx context.Context, gameID string, allowRetained bool) bool {
	if d.plugins == nil {
		return true
	}
	d.log.DebugContext(ctx, "ensuring plugin ready", slog.String("game_id", gameID))
	if d.needsPluginRetry(gameID) {
		d.health.retry(pb.HealthCategory_HEALTH_CATEGORY_PLUGIN)
	}
	if ensureErr := d.plugins.EnsurePlugin(ctx, gameID); ensureErr != nil {
		d.health.failure(pb.HealthCategory_HEALTH_CATEGORY_PLUGIN)
		d.log.ErrorContext(
			ctx,
			pluginDownloadFailedMessage,
			slog.String("game_id", gameID),
			slog.Any("error", ensureErr),
		)
		message := pluginDownloadFailedMessage
		var retained *pluginmgr.RetainedError
		if errors.As(ensureErr, &retained) {
			message = retained.Error()
		}
		d.sendMessage(ctx, &pb.Message{Payload: &pb.Message_PluginDownloadFailed{
			PluginDownloadFailed: &pb.PluginDownloadFailed{GameId: gameID, Message: message},
		}})
		return allowRetained && retained != nil
	}
	return true
}

// Count matching saves in the first populated candidate. A directory
// unit contributes one save regardless of how many members match.
func (d *Daemon) tryDiscoverCandidates(
	ctx context.Context, pathTemplate string, info pluginmgr.PluginInfo,
) (string, int) {
	for _, expanded := range expandPaths(pathTemplate) {
		dirs := d.expandGlob(ctx.Err, expanded, info.ExcludeDirs, func(error) {})
		matching := 0
		for _, dir := range dirs {
			if ctx.Err() != nil {
				return "", 0
			}
			matching += d.discoveredSaveCount(ctx, dir, info)
		}
		if matching > 0 {
			return expanded, matching
		}
	}
	return "", 0
}

func (d *Daemon) discoveredSaveCount(ctx context.Context, dir string, info pluginmgr.PluginInfo) int {
	if !d.saveRootAllowed(dir) || ctx.Err() != nil {
		return 0
	}
	stat, err := d.fs.Stat(dir)
	if err != nil || !stat.IsDir() || ctx.Err() != nil {
		return 0
	}
	if info.Unit == unitDirectory {
		if len(d.directoryUnitMembers(ctx, dir, info.Members, info.ExcludeDirs)) > 0 {
			return 1
		}
		return 0
	}
	entries, err := d.fs.ReadDir(dir)
	if err != nil || ctx.Err() != nil {
		return 0
	}
	return len(d.filterSaveFiles(entries, info.FileExtensions, info.FilePatterns, nil))
}

func (d *Daemon) discoverGames(ctx context.Context) bool {
	if d.plugins == nil {
		return false
	}

	manifests, err := d.plugins.Manifests(ctx)
	if err != nil {
		d.log.WarnContext(ctx, "failed to fetch plugin manifests", slog.Any("error", err))
		return false
	}

	var discovered []DiscoveredGame
	for gameID, info := range manifests {
		if ctx.Err() != nil {
			return false
		}
		pathTemplate, ok := info.DefaultPaths[runtime.GOOS]
		if !ok || pathTemplate == "" {
			continue
		}

		bestExpanded, bestMatching := d.tryDiscoverCandidates(ctx, pathTemplate, info)
		if bestExpanded == "" {
			continue
		}

		d.log.InfoContext(ctx, "game discovered",
			slog.String("game_id", gameID),
			slog.String("name", info.Name),
			slog.String("path", bestExpanded),
			slog.Int("file_count", bestMatching),
		)
		discovered = append(discovered, DiscoveredGame{
			GameID:         gameID,
			Name:           info.Name,
			Path:           bestExpanded,
			FileCount:      bestMatching,
			FileExtensions: info.FileExtensions,
			FilePatterns:   info.FilePatterns,
			ExcludeDirs:    info.ExcludeDirs,
		})
	}

	pbGames := make([]*pb.DiscoveredGame, len(discovered))
	for i, game := range discovered {
		pbGames[i] = &pb.DiscoveredGame{
			GameId:         game.GameID,
			Name:           game.Name,
			Path:           game.Path,
			FileCount:      int32(game.FileCount), // #nosec G115 -- bounded by filesystem limits
			FileExtensions: game.FileExtensions,
			FilePatterns:   game.FilePatterns,
			ExcludeDirs:    game.ExcludeDirs,
		}
	}
	if ctx.Err() != nil {
		return false
	}
	err = d.sendMessageReturningError(
		ctx,
		&pb.Message{Payload: &pb.Message_GamesDiscovered{GamesDiscovered: &pb.GamesDiscovered{
			Games: pbGames,
		}}},
	)
	if err != nil {
		d.log.WarnContext(ctx, "failed to send discovery", slog.Any("error", err))
	}
	return err == nil
}

// matchesMember reports whether rel (a slash-separated file path relative to
// a save directory) matches any of the given include patterns. Members are
// authored with '/' (e.g. "Players/*.sav"), so matching uses path.Match
// (slash-only glob semantics) rather than filepath.Match, which on Windows
// would otherwise compare against OS-separator paths and silently drop every
// nested member. A nil/empty members list matches every file — the default
// for plugins that don't need to narrow the archived set beyond
// exclude_dirs.
func matchesMember(rel string, members []string) bool {
	if len(members) == 0 {
		return true
	}
	for _, pattern := range members {
		if matched, err := path.Match(pattern, rel); err == nil && matched {
			return true
		}
	}
	return false
}

// directoryUnitMembers ignores incomplete directories during discovery.
// It walks dir (respecting excludeDirs, matching the
// daemon's existing case-insensitive exclude semantics) and returns the
// sorted, slash-separated paths — relative to dir — of every file matching
// one of the members include patterns. Recursion is driven by the ReadDir
// entry's own IsDir(), never a followed stat: this matches the watcher's
// parallel walk (watcher.collectDirectoryUnitDirs), so a symlinked
// directory is neither recursed into nor archived, and a symlink cycle
// cannot recurse unbounded. A symlink entry (file or directory) is also
// never treated as a member itself and skipped outright: archiving it would
// read and tar whatever it happens to point at, including a target outside
// the save directory, silently pulling arbitrary host filesystem content
// into a save's tar snapshot.
func (d *Daemon) directoryUnitMembers(ctx context.Context, dir string, members, excludeDirs []string) []string {
	matches, err := d.listMembers(ctx, dir, members, excludeDirs)
	if err != nil {
		return nil
	}
	return matches
}

func (d *Daemon) listMembers(ctx context.Context, dir string, members, excludeDirs []string) ([]string, error) {
	var matches []string
	pending := []string{""}
	for len(pending) > 0 && ctx.Err() == nil {
		last := len(pending) - 1
		prefix := pending[last]
		pending = pending[:last]
		entries, err := d.fs.ReadDir(filepath.Join(dir, prefix))
		if err != nil {
			return nil, &operationError{"list directory members", err}
		}
		for _, entry := range entries {
			if ctx.Err() != nil {
				break
			}
			name := entry.Name()
			child := filepath.Join(prefix, name)
			rel := filepath.ToSlash(child)
			if entry.IsDir() && entry.Type()&fs.ModeSymlink == 0 &&
				!isExcludedDir(name, excludeDirs) && memberSubtree(rel, members) {
				pending = append(pending, child)
			}
			if entry.Type().IsRegular() && matchesMember(rel, members) {
				matches = append(matches, rel)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("listing directory members: %w", err)
	}
	sort.Strings(matches)
	return matches, nil
}

// Reject the complete unit if any member exceeds the parser's own
// MAX_MEMBER_SIZE. A partial world cannot be an authoritative snapshot.
const dirUnitMemberSizeCap = 64 * 1024 * 1024

// dirUnitTotalSizeCap aborts building a directory unit's snapshot once the
// running total of its (post-per-member-cap) member sizes exceeds this.
// Mirrors the parser's own aggregate cap (MAX_TOTAL_SIZE in
// plugins/palworld/parser/src/tarball.rs).
const dirUnitTotalSizeCap = 128 * 1024 * 1024

// aggregateHash reduces a directory unit's per-member content hashes to a
// single SHA-256 over their deterministic serialization: each sorted
// relative path is written length-prefixed (4-byte big-endian length, then
// the path bytes, then the raw 32-byte content hash) with no delimiter
// between entries — a delimited "relpath:hexhash\n" join would let a
// crafted member name (containing ':' or '\n', both legal filename bytes)
// collide two genuinely different snapshots onto the same hash. Comparing
// this scalar across scans is the aggregate (path,hash) dedup: an unchanged
// value means no member's content differs, and no member was added or
// removed since the last acknowledged snapshot.
func aggregateHash(memberHashes map[string][32]byte) [32]byte {
	names := make([]string, 0, len(memberHashes))
	for name := range memberHashes {
		names = append(names, name)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	for _, name := range names {
		var nameLen [4]byte
		binary.BigEndian.PutUint32(
			nameLen[:],
			uint32(len(name)),
		) // #nosec G115 -- member relative paths, bounded by filesystem limits
		buf.Write(nameLen[:])
		buf.WriteString(name)
		h := memberHashes[name]
		buf.Write(h[:])
	}
	return sha256.Sum256(buf.Bytes())
}

// parseAndPush reads the save file, runs the plugin, and pushes the result.
// When preloadedData is non-nil (e.g. a directory archive), it is
// used directly, avoiding a redundant filesystem read.
// When quiet is true (reconnect with unchanged files), ParseStarted and
// ParseCompleted messages are suppressed.
func (d *Daemon) parseAndPush(
	ctx context.Context, gameID, fullPath, fileName string,
	preloadedData []byte, quiet bool, expected ...uint64,
) {
	d.parseScan(ctx, d.beginScan(gameID, fullPath), fileName, preloadedData, quiet, expected...)
}

func (d *Daemon) parseScan(
	ctx context.Context,
	scan *saveScan,
	fileName string,
	preloadedData []byte,
	quiet bool,
	expected ...uint64,
) {
	gameID, fullPath := scan.gameID, scan.path
	if preloadedData != nil {
		if info, err := d.fs.Stat(fullPath); err == nil {
			scan.modified = info.ModTime()
			scan.ranked = true
		}
	}
	defer d.endScan(scan)
	if len(expected) > 0 && scan.generation != expected[0] {
		return
	}
	d.log.DebugContext(ctx, "parsing save file", slog.String("game_id", gameID), slog.String("file_name", fileName))

	// Read before announcing: a file the scan listed but the game has since
	// rotated away (Stellaris autosaves) is not a parse failure — there is
	// nothing to parse — so it must not leave a dangling ParseStarted or a
	// "read file: ... cannot find" ParseFailed behind.
	saveBytes := preloadedData
	if saveBytes == nil && d.skipRead(ctx, scan, nil, quiet) {
		return
	}
	if saveBytes == nil {
		var err error
		if !waitFileIO(ctx, func() { saveBytes, err = d.readPlain(ctx, fullPath) }) {
			return
		}
		if err != nil {
			d.handleSlotReadError(ctx, scan, err)
			return
		}
	}
	if ctx.Err() == nil && (preloadedData != nil || d.verifyRead(ctx, scan, nil)) &&
		d.prepareInput(scan, sha256.Sum256(saveBytes)) {
		d.runScan(ctx, scan, fileName, saveBytes, quiet)
	}
}

func (d *Daemon) handleSlotReadError(ctx context.Context, scan *saveScan, err error) {
	if errors.Is(err, fs.ErrNotExist) {
		d.mu.Lock()
		if d.current(scan) {
			d.forgetSave(scan.key())
		}
		d.mu.Unlock()
	} else {
		d.failedRead(ctx, scan, err)
	}
}

// A swappable runner must check the scan after selecting its module.
// A check before lookup would race a successful plugin promotion.
type swappableRunner interface {
	RunIfCurrent(context.Context, string, string, []byte, func(string), func() bool) (*GameState, error)
}

func (d *Daemon) recordParseFailure(scan *saveScan, err error) {
	key := scan.key()
	d.health.failure(pb.HealthCategory_HEALTH_CATEGORY_PARSE)
	if errors.Is(err, errTooManySections) || errors.Is(err, errDataTooLarge) ||
		errors.Is(err, ErrPluginResultTooLarge) {
		d.mu.Lock()
		if d.current(scan) {
			d.forgetPending(key)
			delete(d.lastPushedSectionHashes, key)
			d.pending[key] = &pendingSave{scan: scan, problem: err.Error(), rejected: true}
		}
		d.mu.Unlock()
	} else {
		d.failedScan(scan)
	}
}

func (d *Daemon) runScan(ctx context.Context, scan *saveScan, fileName string, saveBytes []byte, quiet bool) {
	gameID, key := scan.gameID, scan.key()
	ctx = context.WithValue(ctx, commandSession{}, scan.session)
	if !quiet {
		d.sendScanMessage(ctx, scan, &pb.Message{Payload: &pb.Message_ParseStarted{ParseStarted: &pb.ParseStarted{
			GameId:   gameID,
			FileName: fileName,
		}}})
	}

	// A callback still waiting to send when Run times out must not
	// publish progress after the terminal notice for this scan.
	statusCtx, stopStatus := context.WithCancel(ctx)
	onStatus := func(message string) {
		if quiet || statusCtx.Err() != nil {
			return
		}
		d.sendScanMessage(statusCtx, scan, &pb.Message{Payload: &pb.Message_PluginStatus{PluginStatus: &pb.PluginStatus{
			GameId:   gameID,
			FileName: fileName,
			Message:  message,
		}}})
	}

	current := func() bool {
		d.mu.RLock()
		defer d.mu.RUnlock()
		return d.current(scan)
	}
	var state *GameState
	var err error
	if scan.parseRetry && current() {
		d.health.retry(pb.HealthCategory_HEALTH_CATEGORY_PARSE)
	}
	if runner, ok := d.runner.(swappableRunner); ok {
		state, err = runner.RunIfCurrent(ctx, gameID, fileName, saveBytes, onStatus, current)
	} else {
		if !current() {
			stopStatus()
			return
		}
		state, err = d.runner.Run(ctx, gameID, fileName, saveBytes, onStatus)
	}
	stopStatus()
	if !current() {
		return
	}
	var cache *sectionHashCache
	var push *parsedSnapshot
	if err == nil {
		cache, push, err = d.buildSnapshot(scan, state)
	}
	if err != nil {
		d.recordParseFailure(scan, err)
		d.handleParseFailure(ctx, scan, fileName, err)
		return
	}
	d.mu.Lock()
	if !d.current(scan) {
		d.mu.Unlock()
		return
	}
	scan.parseRetry = false
	delete(d.parseFailures, key)
	identity := d.resolveIdentity(key, state.Identity)
	cache.saveName = identity.SaveName
	push.Identity.Name = identity.SaveName
	d.mu.Unlock()

	if !quiet {
		d.log.InfoContext(ctx, "parse completed")
		d.sendScanMessage(ctx, scan, &pb.Message{Payload: &pb.Message_ParseCompleted{ParseCompleted: &pb.ParseCompleted{
			GameId:        gameID,
			FileName:      fileName,
			Identity:      push.Identity,
			Summary:       state.Summary,
			SectionsCount: int32(len(state.Sections)), // #nosec G115 -- bounded by game limits
		}}})
	}

	d.pushState(ctx, scan, cache, push)
}

func (d *Daemon) handleParseFailure(ctx context.Context, scan *saveScan, fileName string, err error) {
	gameID, key := scan.gameID, scan.key()
	errorType := "PARSE_ERROR_TYPE_PARSE_ERROR"
	message := "Parse failed. Check for plugin updates and retry."
	if errors.Is(err, ErrPluginResultTooLarge) {
		errorType = PluginErrorTypeResourceLimit
		message = ErrPluginResultTooLarge.Error() + ". Check for plugin updates."
	}
	if pluginErr, ok := errors.AsType[*PluginError](err); ok {
		errorType = pluginErr.Type
	}
	failure := parseFailure{
		gameID:      gameID,
		contentHash: scan.input,
		errorType:   toParseErrorType(errorType),
		messageHash: sha256.Sum256([]byte(err.Error())),
	}
	d.mu.Lock()
	previous, ok := d.parseFailures[key]
	d.mu.Unlock()
	if ok && previous.gameID == gameID && previous == failure {
		d.log.DebugContext(
			ctx,
			"suppressed repeated plugin parse failure",
			slog.String("game_id", gameID),
			slog.String("file_name", fileName),
		)
		return
	}
	d.log.ErrorContext(
		ctx,
		"plugin parse failed",
		slog.String("game_id", gameID),
		slog.String("file_name", fileName),
		slog.String("error_type", strings.ToLower(strings.TrimPrefix(failure.errorType.String(), "PARSE_ERROR_TYPE_"))),
		slog.Any("error", err),
	)
	msg := &pb.Message{Payload: &pb.Message_ParseFailed{ParseFailed: &pb.ParseFailed{
		GameId:    gameID,
		FileName:  fileName,
		ErrorType: failure.errorType,
		Message:   message,
	}}}
	d.mu.RLock()
	current := d.current(scan)
	d.mu.RUnlock()
	if !current {
		return
	}
	if d.sendScanMessage(ctx, scan, msg) {
		d.mu.Lock()
		if d.current(scan) {
			d.parseFailures[key] = failure
		}
		d.mu.Unlock()
	}
}

// resolveIdentity substitutes a sticky save name when the parse yielded an
// empty saveName. The plugin contract treats empty as "identity unknown"
// (e.g. a boot-only MTGA Player.log with no login event yet) — every real
// save, including game-scoped saves, carries a non-empty conventional name.
// The daemon prefers the most recently seen non-empty saveName for this
// file path, falling back to unknownSaveName only if none exists.
// lastKnownSaveNames is updated only when the parse itself produced a
// non-empty saveName, so a substituted or fallback name can never overwrite
// a real remembered name.
// Caller holds d.mu.
func (d *Daemon) resolveIdentity(filePath gamePath, identity Identity) Identity {
	if identity.SaveName != "" {
		d.lastKnownSaveNames[filePath] = identity.SaveName
		return identity
	}
	if known, ok := d.lastKnownSaveNames[filePath]; ok {
		identity.SaveName = known
	} else {
		identity.SaveName = unknownSaveName
	}
	return identity
}

func (d *Daemon) handleFrame(ctx context.Context, frame wsconn.Frame) {
	var msg pb.Message
	if err := proto.Unmarshal(frame.Data, &msg); err != nil {
		d.log.WarnContext(ctx, "failed to unmarshal command", slog.Any("error", err))
		return
	}

	d.dispatchCommand(ctx, frame.Session, &msg)
}

// Bind command responses to the issuing socket, including messages produced
// by helpers that may wait for filesystem or plugin work.
type commandSession struct{}

func (d *Daemon) dispatchCommand(ctx context.Context, session uint64, msg *pb.Message) {
	if session != d.socketSession() || ctx.Err() != nil {
		return
	}
	ctx = context.WithValue(ctx, commandSession{}, session)
	switch cmd := msg.Payload.(type) {
	case *pb.Message_ConfigUpdate:
		d.queuePath(ctx, &pathCommand{session: session, update: cmd.ConfigUpdate})
	case *pb.Message_RescanGame:
		d.queuePath(ctx, &pathCommand{session: session, rescan: cmd.RescanGame})
	case *pb.Message_TestPath:
		d.queuePath(ctx, &pathCommand{session: session, probe: cmd.TestPath})
	case *pb.Message_DiscoverGames:
		d.requestDiscovery(ctx, false)
	case *pb.Message_PushSaveResult:
		if len(d.paths) > 0 && cmd.PushSaveResult.Error == pb.PushSaveError_PUSH_SAVE_ERROR_SAVE_REMOVED {
			d.deferRestore(cmd.PushSaveResult)
		}
		d.handlePushSaveResult(ctx, cmd.PushSaveResult)
	case *pb.Message_SourceUpdateAvailable:
		// Only the version selects a manifest. Ignore legacy download fields.
		d.startCheck(ctx, cmd.SourceUpdateAvailable)

	case *pb.Message_PluginAvailable:
		d.enqueueNotice(ctx, cmd.PluginAvailable)
	case *pb.Message_SourceLinked, *pb.Message_RefreshLinkCodeResult:
		d.handlePairingCommand(ctx, session, msg)
	}
}

func (d *Daemon) rescanEnrolled(ctx context.Context, session uint64, id string) {
	// Fold explicit retries into a pending first scan. Bypassing readiness
	// would register the offered contract before its parser has loaded.
	if pending := d.readiness.waiting[id]; pending != nil && pending.session == session {
		pending.reset, pending.quiet = true, false
		return
	}
	d.mu.RLock()
	cfg := d.cfg.Games[id]
	d.mu.RUnlock()
	if !cfg.Enabled {
		return
	}
	req := &scanRequest{cfg: cfg, reset: true, session: session}
	if d.needsPluginRetry(id) {
		d.readiness.waiting[id] = req
		d.enqueueReadiness(ctx, id, req)
		return
	}
	d.requestScan(ctx, id, *req)
}

func (d *Daemon) handlePluginAvailable(ctx context.Context, msg *pb.PluginAvailable) {
	if !d.acquirePlugins(ctx) {
		return
	}
	defer d.releasePlugins()
	if d.plugins == nil {
		d.log.WarnContext(ctx, "received PluginAvailable but no plugin manager configured",
			slog.String("game_id", msg.GameId))
		return
	}

	d.log.InfoContext(ctx, "plugin update available",
		slog.String("game_id", msg.GameId),
		slog.String("version", msg.Version),
	)

	txn, published := d.pluginTransaction(ctx)
	activated, err := d.plugins.ActivateAvailable(txn, msg.GameId, msg.Version)
	if err != nil {
		d.health.failure(pb.HealthCategory_HEALTH_CATEGORY_PLUGIN)
		d.log.ErrorContext(ctx, "failed to download plugin",
			slog.String("game_id", msg.GameId),
			slog.Any("error", err),
		)
		d.sendMessage(ctx, &pb.Message{
			Payload: &pb.Message_PluginDownloadFailed{PluginDownloadFailed: &pb.PluginDownloadFailed{
				GameId:  msg.GameId,
				Message: pluginDownloadFailedMessage,
			}},
		})
		return
	}

	if activated == "" {
		return
	}
	d.pluginActivated(ctx, pluginmgr.Activation{GameID: msg.GameId, Version: activated}, published)
	d.resetPluginTimer()
}

// The socket may have changed during decode or while waiting for d.mu.
// Publish the daemon and local API state together. Rescans and logs can
// block and must run outside both the session guard and the daemon lock.
func (d *Daemon) handlePairingCommand(ctx context.Context, session uint64, msg *pb.Message) {
	var rescan, confirmed bool
	var offered time.Time
	commit := func() {
		d.beginLinkSessionLocked(session, false)
		switch cmd := msg.Payload.(type) {
		case *pb.Message_SourceLinked:
			if !d.awaitingUnlink {
				rescan = d.confirmLink(cmd.SourceLinked.GetUserUuid())
				confirmed = true
			}
		case *pb.Message_RefreshLinkCodeResult:
			rescan, offered = d.acceptLinkCode(cmd.RefreshLinkCodeResult)
		}
	}
	d.lockDelivery()
	if ctx.Err() == nil {
		d.withSession(session, commit)
	}
	d.mu.Unlock()

	if rescan {
		d.rescanSession(ctx)
	}
	if confirmed {
		d.log.InfoContext(ctx, "source linked to user")
	} else if !offered.IsZero() {
		d.log.InfoContext(ctx, "link code received", slog.Time("expires_at", offered))
	}
}

// confirmLink requires d.mu and reports whether to rescan for a new account.
func (d *Daemon) confirmLink(user string) bool {
	changed := !d.sessionLinked || d.sessionUser != user
	if changed {
		// A pending socket's first confirmation may follow its own config.
		if d.linked {
			d.enrollmentGeneration++
		}
		if d.sessionLinked {
			d.configPending = true
		}
		d.resetSession()
		d.sessionLinked, d.sessionUser = true, user
	}
	d.linked = true
	d.linkCode = ""
	d.linkExpiry = time.Time{}
	if d.linkCB.OnLinked != nil {
		d.linkCB.OnLinked()
	}
	d.wakeRepair()
	return d.resumeDelivery(changed)
}

// acceptLinkCode requires d.mu and returns the rescan decision and the
// deadline of any newly published code.
func (d *Daemon) acceptLinkCode(result *pb.RefreshLinkCodeResult) (bool, time.Time) {
	if result.GetLinkCode() == "" || !result.GetExpiresAt().IsValid() {
		return false, time.Time{}
	}
	expiry := result.ExpiresAt.AsTime()
	// Confirmation wins over delayed refresh results. RequestUnlink
	// explicitly returns to pending before sending the account change.
	if d.linked || expiry.Before(d.linkExpiry) {
		return false, time.Time{}
	}
	// Even a late first reply establishes an unlinked source. Retain
	// only its deadline so the heartbeat retries RefreshLinkCode.
	rescan := d.sessionLinked || d.awaitingUnlink
	d.awaitingUnlink = false
	if rescan {
		// Invalidate work admitted while an explicit unlink was in flight too.
		d.resetSession()
		d.sessionLinked, d.sessionUser = false, ""
	}
	d.linkExpiry = expiry
	rescan = d.resumeDelivery(rescan)
	if !expiry.After(time.Now()) {
		d.linkCode = ""
		if d.linkCB.OnPending != nil {
			d.linkCB.OnPending()
		}
		return rescan, time.Time{}
	}
	d.linkCode = result.LinkCode
	if d.linkCB.OnLinkCode != nil {
		d.linkCB.OnLinkCode(d.linkCode, expiry)
	}
	d.wakeRepair()
	return rescan, expiry
}

func (d *Daemon) sendShutdown(ctx context.Context) {
	d.log.InfoContext(ctx, "daemon shutting down")
	d.sendMessage(ctx, &pb.Message{Payload: &pb.Message_SourceOffline{SourceOffline: &pb.SourceOffline{
		Timestamp: timestamppb.Now(),
	}}})
}

// refreshThreshold is how close to expiry we refresh the link code.
const refreshThreshold = 2 * time.Minute

func (d *Daemon) maybeRefreshLinkCode(ctx context.Context) {
	if !d.mu.TryRLock() {
		return
	}
	linked := d.linked
	expiry := d.linkExpiry
	d.mu.RUnlock()

	if linked || expiry.IsZero() {
		return
	}

	if time.Until(expiry) < refreshThreshold {
		d.sendMessage(ctx, &pb.Message{Payload: &pb.Message_RefreshLinkCode{RefreshLinkCode: &pb.RefreshLinkCode{}}})
	}
}

// configGameResult is the per-game result of applying a ConfigUpdate.
type configGameResult struct {
	refused      bool
	Success      bool   `json:"success"`
	Error        string `json:"error"`
	ResolvedPath string `json:"resolvedPath"`
}

// defaultSaveRoots returns the locally-computed allowlist of directory roots
// the daemon may read/enumerate for saves: the user's home subtree plus a
// small per-OS set of known game/save roots. The server may select paths
// WITHIN these roots but can never cause the daemon to escape them
// (finding 4.3 / R12). Empty result means nothing is allowed (fail closed).
func defaultSaveRoots() []string {
	var roots []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		roots = append(roots, filepath.Clean(home))
	}
	if runtime.GOOS == linuxOS {
		// Steam Deck / Linux removable media (Steam libraries on SD cards).
		roots = append(roots, "/run/media", "/media", "/mnt")
	}
	// Windows: home (%USERPROFILE%) covers %APPDATA%/%LOCALAPPDATA%; extra
	// fixed drives are intentionally NOT blanket-allowed. macOS: ~/Library is
	// under home. Home is the safe default on both.
	return roots
}

// refuseDisallowedSavePath returns a refusal result (and refused=true) when a
// resolved SavePath escapes the local save-root allowlist (finding 4.3 / R12).
func (d *Daemon) refuseDisallowedSavePath(
	ctx context.Context, gameID, resolvedPath string,
) (configGameResult, bool) {
	if resolvedPath == "" || d.saveRootAllowed(resolvedPath) {
		return configGameResult{}, false
	}
	d.log.WarnContext(ctx, "config save path outside allowed roots, refusing game",
		slog.String("game_id", gameID),
		slog.String("path", resolvedPath),
	)
	return configGameResult{
		refused:      true,
		Error:        "save path outside allowed roots",
		ResolvedPath: resolvedPath,
	}, true
}

// saveRootAllowed reports whether path (already expanded) resolves, after
// symlink resolution of its deepest existing ancestor, inside one of the
// locally-computed allowed save roots. Containment uses a separator boundary
// so /home/u-evil does not match root /home/u.
func (d *Daemon) saveRootAllowed(path string) bool {
	if path == "" {
		return false
	}
	abs, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return false
	}
	return d.resolvedAllowed(d.resolveDeepest(abs))
}

func (d *Daemon) resolvedAllowed(resolved string) bool {
	for _, root := range d.allowedSaveRoots {
		rc, absErr := filepath.Abs(filepath.Clean(root))
		if absErr != nil {
			continue
		}
		if linked, e := d.fs.EvalSymlinks(rc); e == nil {
			rc = linked
		}
		sep := string(filepath.Separator)
		boundary := rc
		if !strings.HasSuffix(boundary, sep) {
			boundary += sep
		}
		if resolved == rc || strings.HasPrefix(resolved, boundary) {
			return true
		}
	}
	return false
}

// resolveDeepest resolves symlinks on the deepest existing ancestor of abs
// and re-appends the non-existent remainder, so a not-yet-created save dir is
// still checked against its real (symlink-resolved) location.
func (d *Daemon) resolveDeepest(abs string) string {
	current := abs
	var suffix string
	for {
		if _, err := d.fs.Stat(current); err == nil {
			linked, evalErr := d.fs.EvalSymlinks(current)
			if evalErr != nil {
				linked = current
			}
			if suffix == "" {
				return linked
			}
			return filepath.Join(linked, suffix)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return abs // reached the FS root, nothing exists
		}
		suffix = filepath.Join(filepath.Base(current), suffix)
		current = parent
	}
}

func (d *Daemon) applyConfig(ctx context.Context, cmd *pathCommand) {
	d.log.InfoContext(ctx, "config update received", slog.Int("game_count", len(cmd.update.Games)))
	next := cmd.next
	previous, ok := d.commitEnrollment(ctx, cmd)
	if !ok {
		return
	}
	if d.cachedSource != d.cfg.SourceUUID {
		d.persistEnrollment(ctx)
	}
	for id, old := range previous {
		if game, present := next[id]; !present || old.Enabled && !sameConfig(old, game) {
			d.unwatchGame(ctx, id)
		}
	}
	// An identical full update can be the missing enrollment confirmation.
	// Changed games get their own readiness checks below.
	if d.confirmEnrollment(cmd.session) {
		d.rescanSession(ctx)
	}
	d.prepareEnrollment(ctx, cmd.session, previous, cmd, false)
}

func (d *Daemon) sendConfigResult(ctx context.Context, results map[string]configGameResult) {
	pbResults := make(map[string]*pb.GameConfigResult, len(results))
	for gameID, result := range results {
		if !result.refused && d.needsPluginRetry(gameID) {
			result.Success, result.Error = false, pluginDownloadFailedMessage
		} else if result.Success {
			result = d.coverageResult(gameID, result)
		}
		pbResults[gameID] = &pb.GameConfigResult{
			Success:      result.Success,
			Error:        result.Error,
			ResolvedPath: result.ResolvedPath,
		}
	}
	d.sendMessage(ctx, &pb.Message{Payload: &pb.Message_ConfigResult{ConfigResult: &pb.ConfigResult{
		Results: pbResults,
	}}})
}

func (d *Daemon) resolveEnrollment(
	ctx context.Context, session uint64, update *pb.ConfigUpdate,
) (map[string]GameConfig, map[string]configGameResult) {
	// This is a full replacement. Resolve enabled paths before committing even
	// the removals, since a reconnect can retire the command during any Stat.
	next := make(map[string]GameConfig, len(update.Games))
	results := make(map[string]configGameResult, len(update.Games))
	for gameID, newGame := range update.Games {
		if ctx.Err() != nil || session != d.socketSession() {
			return nil, nil
		}
		if !newGame.GetEnabled() {
			next[gameID] = GameConfig{}
			continue
		}
		resolvedPath, found := d.resolveFirstValid(ctx, newGame.SavePath, newGame.ExcludeDirs)
		if ctx.Err() != nil {
			return nil, nil
		}
		if res, refused := d.refuseDisallowedSavePath(ctx, gameID, resolvedPath); refused {
			results[gameID] = res
			continue
		}
		result := configGameResult{Success: found, ResolvedPath: resolvedPath}
		if !found {
			result.Error = fmt.Sprintf("path not found: %s", resolvedPath)
		}
		results[gameID] = result
		next[gameID] = GameConfig{
			SavePath:       resolvedPath,
			Enabled:        newGame.Enabled,
			FileExtensions: newGame.FileExtensions,
			FilePatterns:   newGame.FilePatterns,
			ExcludeDirs:    newGame.ExcludeDirs,
			ExcludeSaves:   newGame.ExcludeSaves,
		}
	}
	return next, results
}

// Commit all games at one socket generation. Hold the transport lock only
// for the map swap. d.mu keeps the new map and invalidations indivisible to
// workers, and all filesystem and watcher operations run outside both locks.
func (d *Daemon) commitEnrollment(ctx context.Context, cmd *pathCommand) (map[string]GameConfig, bool) {
	d.lockDelivery()
	defer d.mu.Unlock()
	if cmd.generation != d.enrollmentGeneration || d.awaitingUnlink {
		return nil, false
	}
	next, requested := cmd.next, cmd.update.GetGames()
	previous := d.cfg.Games
	for id, old := range previous {
		if _, present := next[id]; !present && requested[id] != nil && !d.configPending && !d.linkPending {
			// An invalid replacement path retains the prior safe configuration.
			next[id] = old
		}
	}
	if ctx.Err() != nil || !d.withSession(cmd.session, func() { d.cfg.Games = next }) {
		return nil, false
	}
	for id, old := range previous {
		if game, present := next[id]; !present || !sameConfig(old, game) {
			d.invalidateGame(id)
			delete(d.unready, id)
			d.cachedSource = ""
		}
	}
	maps.DeleteFunc(d.revisions, func(_ string, r cachedRevision) bool { return !next[r.Game].Enabled })
	if len(previous) != len(next) {
		d.cachedSource = ""
	}
	return previous, true
}

func (d *Daemon) persistEnrollment(ctx context.Context) {
	d.cachedSource = ""
	if d.configDir == "" || d.cfg.SourceUUID == "" {
		return
	}
	d.mu.RLock()
	games := make(map[string]GameConfig, len(d.cfg.Games))
	maps.Copy(games, d.cfg.Games)
	d.mu.RUnlock()
	if err := saveConfigCache(d.configDir, d.cfg.SourceUUID, games); err != nil {
		d.log.WarnContext(ctx, "failed to save config cache", slog.Any("error", err))
		return
	}
	d.cachedSource = d.cfg.SourceUUID
}

func (d *Daemon) handleTestPath(ctx context.Context, gameID, path string) {
	d.mu.RLock()
	gameCfg := d.cfg.Games[gameID]
	d.mu.RUnlock()

	dirs := d.expandGlob(ctx.Err, path, gameCfg.ExcludeDirs, func(error) {})
	var allFileNames []string
	for _, dir := range dirs {
		if ctx.Err() != nil {
			return
		}
		// Defense-in-depth: never enumerate a directory the server pointed us
		// at if it resolves outside the local save-root allowlist (finding
		// 4.3 / R12). This blocks the server-driven home-dir enumeration
		// primitive without trusting any server-supplied path.
		if !d.saveRootAllowed(dir) {
			d.log.WarnContext(ctx, "test path outside allowed save roots, refusing to enumerate",
				slog.String("game_id", gameID),
				slog.String("path", dir),
			)
			continue
		}
		info, err := d.fs.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		entries, err := d.fs.ReadDir(dir)
		if err != nil {
			continue
		}
		allFileNames = append(
			allFileNames,
			d.filterSaveFiles(entries, gameCfg.FileExtensions, gameCfg.FilePatterns, gameCfg.ExcludeSaves)...,
		)
	}

	if ctx.Err() != nil {
		return
	}
	d.sendMessage(ctx, &pb.Message{Payload: &pb.Message_TestPathResult{TestPathResult: &pb.TestPathResult{
		GameId:     gameID,
		Path:       path,
		Valid:      len(allFileNames) > 0,
		FilesFound: int32(len(allFileNames)), // #nosec G115 -- bounded by filesystem limits
		FileNames:  allFileNames,
	}}})
}

func (d *Daemon) filterSaveFiles(
	entries []fs.DirEntry, extensions, patterns, excludeSaves []string,
) []string {
	var names []string
	for _, entry := range entries {
		if entry.IsDir() || !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		if !d.admits(GameConfig{FileExtensions: extensions, FilePatterns: patterns, ExcludeSaves: excludeSaves}, name) {
			continue
		}
		names = append(names, name)
	}
	return names
}

// matchesPattern checks if filename matches any pattern. Patterns use glob
// semantics by default; a pattern prefixed with "regex:" is matched as a
// regular expression instead.
func (d *Daemon) matchesPattern(name string, patterns []string) bool {
	for _, pat := range patterns {
		if strings.HasPrefix(pat, "regex:") {
			if d.regexPatterns.matches(pat, name) {
				return true
			}
			continue
		}
		matched, err := filepath.Match(pat, name)
		if err != nil {
			continue // malformed pattern — skip
		}
		if matched {
			return true
		}
	}
	return false
}

func matchesExtension(ext string, extensions []string) bool {
	for _, want := range extensions {
		if strings.EqualFold(ext, want) {
			return true
		}
	}
	return false
}

func (d *Daemon) sendMessage(ctx context.Context, msg *pb.Message) {
	if err := d.sendMessageReturningError(ctx, msg); err != nil {
		d.log.WarnContext(ctx, "failed to send message", slog.Any("error", err))
	}
}

func (d *Daemon) sendMessageReturningError(ctx context.Context, msg *pb.Message) error {
	data, err := proto.Marshal(msg)
	if err != nil {
		d.log.ErrorContext(ctx, "failed to marshal proto message", slog.Any("error", err))
		return fmt.Errorf("marshal proto message: %w", err)
	}
	if session, ok := ctx.Value(commandSession{}).(uint64); ok {
		return d.sendControl(data, func(frame []byte) error { return d.sendSession(session, frame) })
	}
	return d.sendCompressed(data)
}

// sendSession never redirects a command response or upload after reconnect.
func (d *Daemon) sendSession(session uint64, frame []byte) error {
	var err error
	if socket, ok := d.ws.(interface{ SendSession(uint64, []byte) error }); ok {
		err = socket.SendSession(session, frame)
	} else if session != d.socketSession() {
		return wsconn.ErrDisconnected
	} else {
		err = d.ws.Send(frame)
	}
	if err != nil {
		return errors.Join(errors.New("session write failed"), err)
	}
	return nil
}

// withSession protects a short in-memory commit after blocking preparation.
// The caller holds d.mu and must not perform I/O or reenter the transport.
func (d *Daemon) withSession(session uint64, commit func()) bool {
	if socket, ok := d.ws.(interface{ WithSession(uint64, func()) bool }); ok {
		return socket.WithSession(session, commit)
	}
	if session != d.socketSession() {
		return false
	}
	commit()
	return true
}

// sendCompressed gzip-compresses data and sends it over the WebSocket.
func (d *Daemon) sendCompressed(data []byte) error {
	return d.sendControl(data, d.ws.Send)
}

// A slow delivery must not hold the heartbeat or update stream. Both
// streams retain their buffers until the synchronous socket write returns.
type frameCompressor struct {
	compressor *gzip.Writer
	compressed bytes.Buffer
}

func (d *Daemon) sendControl(data []byte, send func([]byte) error) error {
	d.controlMu.Lock()
	defer d.controlMu.Unlock()
	return d.controlFrames.send(data, send)
}

func (d *Daemon) compressAndSend(data []byte, send func([]byte) error) error {
	d.compressionMu.Lock()
	defer d.compressionMu.Unlock()
	return d.deliveryFrames.send(data, send)
}

func (d *frameCompressor) send(data []byte, send func([]byte) error) error {
	buf := &d.compressed
	buf.Reset()
	if d.compressor == nil {
		d.compressor = gzip.NewWriter(buf)
	} else {
		d.compressor.Reset(buf)
	}
	gz := d.compressor
	defer func() {
		// Don't retain an unusually large backing array between heartbeats.
		if buf.Cap() > 64<<10 {
			*buf = bytes.Buffer{}
		}
	}()
	if _, err := gz.Write(data); err != nil {
		return errors.Join(fmt.Errorf("gzip write: %w", err), gz.Close())
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("gzip close: %w", err)
	}
	if err := send(buf.Bytes()); err != nil {
		// Join retains context without formatting the transport error before logging.
		return errors.Join(errors.New("websocket send failed"), err)
	}
	return nil
}

// toParseErrorType converts a string error type to the proto enum.
func toParseErrorType(errorType string) pb.ParseErrorType {
	switch errorType {
	case pluginErrorTypeUnsupportedVersion:
		return pb.ParseErrorType_PARSE_ERROR_TYPE_UNSUPPORTED_VERSION
	case pluginErrorTypeCorruptFile:
		return pb.ParseErrorType_PARSE_ERROR_TYPE_CORRUPT_FILE
	case pluginErrorTypeParseError:
		return pb.ParseErrorType_PARSE_ERROR_TYPE_PARSE_ERROR
	case PluginErrorTypeResourceLimit:
		return pb.ParseErrorType_PARSE_ERROR_TYPE_RESOURCE_LIMIT
	}
	if v, ok := pb.ParseErrorType_value[errorType]; ok {
		return pb.ParseErrorType(v)
	}
	return pb.ParseErrorType_PARSE_ERROR_TYPE_PARSE_ERROR
}

// toProtoIdentity converts a daemon Identity to a proto SaveIdentity.
func toProtoIdentity(id Identity) *pb.SaveIdentity {
	si := &pb.SaveIdentity{Name: id.SaveName, DisplayName: id.DisplayName}
	if len(id.Extra) > 0 {
		extra, err := structpb.NewStruct(id.Extra)
		if err == nil {
			si.Extra = extra
		}
	}
	return si
}
