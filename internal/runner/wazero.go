// Package runner provides WASM plugin execution using the wazero runtime.
package runner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/sys"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
	"github.com/joshsymonds/savecraft-client/internal/signing"
)

const maxResultSize = 2 * 1024 * 1024 // 2MB

// Allow modest non-result lines over the result limit while keeping reads bounded.
const maxBufferedPluginLineSize = maxResultSize + 64*1024

var errPluginProducedNoResult = errors.New("plugin produced no result")

// defaultMaxMemoryPages caps a plugin's Wasm linear memory. 1 page = 64 KiB,
// so 49152 pages = 3 GiB. This stays below the wasm32 ceiling of 65536 pages
// (4 GiB, above which wazero panics) while leaving room for the largest real
// parser workloads: whole-world saves that are decoded into an in-memory
// property tree (Palworld's Level.sav — see plugins/palworld/parser/src/
// tarball.rs, whose caps are sized against this budget) and multi-hundred-MiB
// grand-strategy saves. Pages are committed only as the guest grows, so a
// small save costs nothing extra; a plugin that grows past the cap traps
// instead of OOM-killing the long-lived daemon, and Run reports that trap as
// a structured resource_limit error (see oomFromStderr).
const defaultMaxMemoryPages uint32 = 49152

// wasmPagesPerMiB converts a page count (64 KiB pages) to MiB.
const wasmPagesPerMiB = 16

// oomFromStderr reports whether a plugin's stderr shows it died allocating,
// i.e. it hit the wasm memory cap rather than crashing for another reason.
// The guest allocators print a fixed marker just before aborting on a failed
// allocation: Rust's default alloc-error handler writes "memory allocation
// of N bytes failed"; the Go runtime writes "fatal error: out of memory" /
// "runtime: out of memory".
func oomFromStderr(stderr []byte) bool {
	return bytes.Contains(stderr, []byte("memory allocation of")) ||
		bytes.Contains(stderr, []byte("out of memory"))
}

// Keep only a bounded diagnostic excerpt. Continue checking for allocation
// traps across writes even after the excerpt fills.
type guestLog struct {
	excerpt []byte
	tail    []byte
	oom     bool
}

func (l *guestLog) Write(chunk []byte) (int, error) {
	const excerptSize = 4096
	const overlap = len("memory allocation of") - 1
	l.excerpt = append(l.excerpt, chunk[:min(len(chunk), excerptSize-len(l.excerpt))]...)
	if !l.oom {
		l.tail = append(l.tail, chunk[:min(len(chunk), overlap)]...)
		l.oom = oomFromStderr(l.tail) || oomFromStderr(chunk)
		suffix := l.tail
		if len(chunk) >= overlap {
			suffix = chunk
		}
		l.tail = append(l.tail[:0], suffix[max(0, len(suffix)-overlap):]...)
	}
	return len(chunk), nil
}

func (l *guestLog) String() string { return string(l.excerpt) }

// defaultParseTimeout bounds a single plugin execution. Combined with
// WithCloseOnContextDone, a wedged or infinite-looping plugin is unwound
// rather than pinning a daemon goroutine (and OS thread) forever. Sized with
// margin over legitimate large-save parses.
const defaultParseTimeout = 60 * time.Second

// Option configures a WazeroRunner.
type Option func(*WazeroRunner)

// WithVerifier enables Ed25519 signature verification on plugin load.
// When set, LoadPlugin requires a valid signature for the WASM bytes.
func WithVerifier(publicKey ed25519.PublicKey) Option {
	return func(wr *WazeroRunner) {
		wr.verifier = func(wasmBytes, sigBytes []byte) error {
			return signing.Verify(publicKey, wasmBytes, sigBytes)
		}
	}
}

// WithMemoryLimitPages overrides the per-plugin Wasm memory cap (in 64 KiB
// pages). Production uses defaultMaxMemoryPages; tests use a small value to
// exercise the limit deterministically. It can only tighten or set the cap,
// never disable it — there is always a finite limit.
func WithMemoryLimitPages(pages uint32) Option {
	return func(wr *WazeroRunner) {
		wr.maxMemoryPages = pages
	}
}

// WithParseTimeout overrides the per-execution timeout. Production uses
// defaultParseTimeout; tests use a short value to exercise the timeout path.
func WithParseTimeout(d time.Duration) Option {
	return func(wr *WazeroRunner) {
		wr.parseTimeout = d
	}
}

// WazeroRunner runs WASM plugins using the wazero runtime.
// It satisfies the daemon.Runner interface.
type WazeroRunner struct {
	runtime        wazero.Runtime
	modules        map[string]*pluginModule
	mu             sync.Mutex
	busy           sync.WaitGroup
	closed         bool
	counter        atomic.Uint64
	verifier       func(wasmBytes, sigBytes []byte) error
	maxMemoryPages uint32
	parseTimeout   time.Duration
}

// NewWazeroRunner creates a new WazeroRunner backed by a wazero runtime with
// WASI snapshot preview1 support.
func NewWazeroRunner(ctx context.Context, opts ...Option) (*WazeroRunner, error) {
	wr := &WazeroRunner{
		modules:        make(map[string]*pluginModule),
		maxMemoryPages: defaultMaxMemoryPages,
		parseTimeout:   defaultParseTimeout,
	}
	// Options must be applied before the runtime is created: the memory cap is
	// fixed at runtime-config time.
	for _, opt := range opts {
		opt(wr)
	}

	cfg := wazero.NewRuntimeConfig().
		WithMemoryLimitPages(wr.maxMemoryPages).
		// Terminate guest execution when the call context is canceled or
		// times out, so an untrusted plugin cannot wedge a goroutine/OS
		// thread forever.
		WithCloseOnContextDone(true)
	rt := wazero.NewRuntimeWithConfig(ctx, cfg)
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		if closeErr := rt.Close(ctx); closeErr != nil {
			return nil, errors.Join(
				fmt.Errorf("instantiate wasi: %w", err),
				fmt.Errorf("close runtime: %w", closeErr),
			)
		}
		return nil, fmt.Errorf("instantiate wasi: %w", err)
	}
	wr.runtime = rt
	return wr, nil
}

// The map and each in-flight Run own one reference. A swap must not
// close a compiled module between lookup and instantiation.
type pluginModule struct {
	compiled wazero.CompiledModule
	refs     atomic.Int64
}

func (m *pluginModule) release(ctx context.Context) {
	if m.refs.Add(-1) == 0 {
		if err := m.compiled.Close(context.WithoutCancel(ctx)); err != nil {
			slog.Default().WarnContext(ctx, "failed to close compiled plugin", slog.Any("error", err))
		}
	}
}

// LoadPlugin compiles and immediately registers a WASM binary.
func (wr *WazeroRunner) LoadPlugin(ctx context.Context, gameID string, wasmBytes, sigBytes []byte) error {
	return wr.LoadPluginWithCommit(ctx, gameID, wasmBytes, sigBytes, nil)
}

// LoadPluginWithCommit verifies and compiles while the old parser remains
// available. Under the lookup lock, commit publishes the staged cache. Once
// it succeeds only a non-failing pointer swap remains.
func (wr *WazeroRunner) LoadPluginWithCommit(
	ctx context.Context, gameID string, wasmBytes, sigBytes []byte, commit func() error,
) error {
	wr.mu.Lock()
	if wr.closed {
		wr.mu.Unlock()
		return errors.New("runner closed")
	}
	wr.busy.Add(1)
	wr.mu.Unlock()
	defer wr.busy.Done()

	if wr.verifier != nil {
		if err := wr.verifier(wasmBytes, sigBytes); err != nil {
			return fmt.Errorf("verify plugin %s: %w", gameID, err)
		}
	}
	compiled, err := wr.runtime.CompileModule(ctx, wasmBytes)
	if err != nil {
		return fmt.Errorf("compile plugin %s: %w", gameID, err)
	}
	next := &pluginModule{compiled: compiled}
	next.refs.Store(1)

	// Run relies on the WASI command ABI. Instantiation alone succeeds
	// even if there is no _start function to invoke.
	start := compiled.ExportedFunctions()["_start"]
	if start == nil || len(start.ParamTypes()) != 0 || len(start.ResultTypes()) != 0 {
		next.release(ctx)
		return fmt.Errorf("plugin %s must export WASI _start with no parameters or results", gameID)
	}

	// Compilation alone does not resolve imports. Link an anonymous instance
	// before publication without invoking the command's WASI _start.
	probeCtx, cancel := context.WithTimeout(ctx, wr.parseTimeout)
	defer cancel()
	probe, err := wr.runtime.InstantiateModule(
		probeCtx,
		compiled,
		wazero.NewModuleConfig().WithName("").WithStartFunctions(),
	)
	if err == nil {
		err = probe.Close(context.WithoutCancel(ctx))
	}
	if err != nil {
		next.release(ctx)
		return fmt.Errorf("instantiate plugin %s: %w", gameID, err)
	}

	wr.mu.Lock()
	defer wr.mu.Unlock()
	switch {
	case wr.closed:
		err = errors.New("runner closed")
	case ctx.Err() != nil:
		err = ctx.Err()
	case commit != nil:
		err = commit()
	}
	if err != nil {
		next.release(ctx)
		return fmt.Errorf("activate plugin %s: %w", gameID, err)
	}
	old := wr.modules[gameID]
	wr.modules[gameID] = next
	if old != nil {
		old.release(ctx)
	}
	return nil
}

// Run executes the plugin for gameID, feeding saveBytes on stdin and parsing ndjson from stdout.
// Run coalesces progress while onStatus is busy. A callback already in
// progress may finish after cancellation. Returns the final GameState or an error.
func (wr *WazeroRunner) Run(
	ctx context.Context,
	gameID string,
	fileName string,
	saveBytes []byte,
	onStatus func(string),
) (*daemon.GameState, error) {
	return wr.RunIfCurrent(ctx, gameID, fileName, saveBytes, onStatus, nil)
}

// RunIfCurrent pins the module before checking the scan that selected its
// input. Publication retires old scans under the same module lookup lock.
func (wr *WazeroRunner) RunIfCurrent(
	ctx context.Context,
	gameID, fileName string,
	saveBytes []byte,
	onStatus func(string),
	current func() bool,
) (*daemon.GameState, error) {
	wr.mu.Lock()
	module := wr.modules[gameID]
	if wr.closed || module == nil {
		wr.mu.Unlock()
		return nil, fmt.Errorf("no plugin loaded for game %s", gameID)
	}
	wr.busy.Add(1)
	module.refs.Add(1)
	wr.mu.Unlock()
	defer wr.busy.Done()
	defer module.release(ctx)

	if current != nil && !current() {
		return nil, errors.New("save scan retired")
	}

	return wr.execute(ctx, module, gameID, fileName, saveBytes, onStatus)
}

func (wr *WazeroRunner) execute(
	ctx context.Context, module *pluginModule, gameID, fileName string, saveBytes []byte, onStatus func(string),
) (*daemon.GameState, error) {
	stdoutR, stdoutW := io.Pipe()
	var stderr guestLog

	id := wr.counter.Add(1)
	config := wazero.NewModuleConfig().
		WithName(fmt.Sprintf("plugin-%s-%d", gameID, id)).
		WithStdin(bytes.NewReader(saveBytes)).
		WithStdout(stdoutW).
		WithStderr(&stderr).
		WithArgs(gameID, fileName) // argv[0]=gameID, argv[1]=fileName

	var (
		result   *daemon.GameState
		parseErr error
	)

	// Bound every execution. With WithCloseOnContextDone(true) a timeout or a
	// parent-context cancel unwinds the guest instead of pinning this
	// goroutine (and its OS thread) forever.
	runCtx, cancel := context.WithTimeout(ctx, wr.parseTimeout)
	defer cancel()

	var wg sync.WaitGroup
	wg.Go(func() {
		result, parseErr = wr.parseRunOutput(runCtx, stdoutR, onStatus)
	})

	mod, instantiateErr := wr.runtime.InstantiateModule(runCtx, module.compiled, config)
	if err := stdoutW.Close(); err != nil {
		return nil, fmt.Errorf("close stdout pipe: %w", err)
	}
	wg.Wait()

	if mod != nil {
		// Tear down with a context independent of runCtx: cleanup must run
		// even when the execution was canceled or timed out.
		if err := mod.Close(context.WithoutCancel(ctx)); err != nil {
			return nil, fmt.Errorf("close module: %w", err)
		}
	}

	// Structured ndjson error always takes priority.
	if parseErr != nil && !errors.Is(parseErr, errPluginProducedNoResult) {
		return nil, parseErr
	}

	// A canceled/timed-out execution surfaces as a clear error rather than
	// the opaque trap that WithCloseOnContextDone raises.
	if ctxErr := runCtx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("plugin %s execution aborted: %w (stderr: %s)", gameID, ctxErr, stderr.String())
	}

	// Handle WASI exit codes.
	if instantiateErr != nil {
		var exitErr *sys.ExitError
		if errors.As(instantiateErr, &exitErr) && exitErr.ExitCode() == 0 {
			instantiateErr = nil
		}
		if instantiateErr != nil {
			// A guest that died allocating hit the memory cap: report it as a
			// structured resource_limit error so the daemon forwards a
			// RESOURCE_LIMIT ParseFailed instead of a generic parse error.
			if stderr.oom {
				return nil, &daemon.PluginError{
					Type: daemon.PluginErrorTypeResourceLimit,
					Message: fmt.Sprintf(
						"plugin ran out of memory parsing %s: exceeded the %d MiB limit (%v)",
						fileName, wr.maxMemoryPages/wasmPagesPerMiB, instantiateErr,
					),
				}
			}
			return nil, fmt.Errorf("plugin execution failed: %w (stderr: %s)", instantiateErr, stderr.String())
		}
	}

	if result == nil {
		return nil, fmt.Errorf("plugin produced no result (stderr: %s)", stderr.String())
	}

	return result, nil
}

// Progress is best effort. Keep the first update and at most the latest
// pending one while a send is in flight, so a slow socket cannot back up
// the guest's stdout pipe. Join delivery before returning a result. On
// timeout only the in-flight callback may finish independently.
func (wr *WazeroRunner) parseRunOutput(
	ctx context.Context, stdout io.Reader, onStatus func(string),
) (*daemon.GameState, error) {
	if onStatus == nil {
		return wr.parsePluginOutput(stdout, nil)
	}
	var pending chan string
	done := make(chan struct{})
	result, err := wr.parsePluginOutput(stdout, func(message string) {
		if pending == nil {
			pending = make(chan string, 1)
			go func() {
				defer close(done)
				for ctx.Err() == nil {
					onStatus(message)
					var ok bool
					message, ok = <-pending
					if !ok {
						return
					}
				}
			}()
			return
		}
		select {
		case <-pending:
		default:
		}
		pending <- message
	})
	if pending != nil {
		close(pending)
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	return result, err
}

// parsePluginOutput reads ndjson lines from the plugin's stdout, forwarding
// status messages via onStatus and returning the parsed GameState or error.
func (wr *WazeroRunner) parsePluginOutput(
	stdoutR io.Reader,
	onStatus func(string),
) (*daemon.GameState, error) {
	scanner := bufio.NewScanner(stdoutR)
	splitter := &pluginLineSplitter{}
	scanner.Split(splitter.split)
	scanner.Buffer(make([]byte, 0, 64*1024), maxBufferedPluginLineSize+1)

	var (
		result   *daemon.GameState
		parseErr error
	)

	for scanner.Scan() {
		// Keep draining the pipe so the guest can finish writing. A result
		// is authoritative only if it was the final line.
		if parseErr != nil {
			continue
		}
		if splitter.consumeLineTooLong() {
			parseErr = daemon.ErrPluginResultTooLarge
			continue
		}
		if result != nil {
			parseErr = errors.New("unexpected output after plugin result")
			continue
		}
		line := scanner.Bytes()
		var msg pluginLine
		if err := json.Unmarshal(line, &msg); err != nil {
			// Allow leading plain-text noise, but a malformed NDJSON
			// object could be a failed attempt at a terminal record.
			if bytes.HasPrefix(bytes.TrimSpace(line), []byte("{")) {
				parseErr = errors.New("malformed plugin output")
			}
			continue
		}

		switch msg.Type {
		case "status":
			if onStatus != nil {
				onStatus(msg.Message)
			}
		case "result":
			result, parseErr = msg.gameState(len(line))
		case "error":
			parseErr = &daemon.PluginError{
				Type:       msg.ErrorType,
				Message:    msg.Message,
				ByteOffset: msg.ByteOffset,
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read plugin output: %w", err)
	}
	if parseErr != nil {
		return nil, parseErr
	}
	if result == nil {
		return nil, errPluginProducedNoResult
	}

	return result, nil
}

func (msg *pluginLine) gameState(size int) (*daemon.GameState, error) {
	if size > maxResultSize {
		return nil, daemon.ErrPluginResultTooLarge
	}
	if msg.Identity.GameID == "" {
		return nil, errors.New("missing game identity in plugin result")
	}
	return &daemon.GameState{
		Identity: daemon.Identity{
			SaveName:    msg.Identity.SaveName,
			GameID:      msg.Identity.GameID,
			Extra:       msg.Identity.Extra,
			DisplayName: msg.Identity.DisplayName,
		},
		Summary:  msg.Summary,
		Sections: msg.Sections,
	}, nil
}

// pluginLineSplitter bounds plugin output buffering so an oversized result is
// reported as a size error instead of an opaque scanner token error. It drains
// the rest of an oversized line without buffering it.
type pluginLineSplitter struct {
	lineTooLong    bool
	discardingLine bool
}

func (s *pluginLineSplitter) split(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if s.discardingLine {
		if newline := bytes.IndexByte(data, '\n'); newline >= 0 {
			s.discardingLine = false
			return newline + 1, nil, nil
		}
		return len(data), nil, nil
	}

	if newline := bytes.IndexByte(data, '\n'); newline >= 0 {
		return newline + 1, data[:newline], nil
	}
	if len(data) > maxBufferedPluginLineSize {
		s.lineTooLong = true
		s.discardingLine = !atEOF
		return len(data), data[:maxBufferedPluginLineSize], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func (s *pluginLineSplitter) consumeLineTooLong() bool {
	if !s.lineTooLong {
		return false
	}
	s.lineTooLong = false
	return true
}

// Close shuts down the wazero runtime.
func (wr *WazeroRunner) Close(ctx context.Context) error {
	wr.mu.Lock()
	wr.closed = true
	wr.mu.Unlock()
	wr.busy.Wait()

	wr.mu.Lock()
	defer wr.mu.Unlock()
	for _, m := range wr.modules {
		m.release(ctx)
	}
	clear(wr.modules)
	if err := wr.runtime.Close(context.WithoutCancel(ctx)); err != nil {
		return fmt.Errorf("close wazero runtime: %w", err)
	}
	return nil
}

// pluginLine represents one line of ndjson from plugin stdout.
type pluginLine struct {
	Type string `json:"type"`

	// status
	Message string `json:"message,omitempty"`

	// result
	Identity pluginIdentity            `json:"identity"`
	Summary  string                    `json:"summary,omitempty"`
	Sections map[string]daemon.Section `json:"sections,omitempty"`

	// error
	ErrorType  string `json:"errorType,omitempty"`
	ByteOffset int64  `json:"byteOffset,omitempty"`
}

type pluginIdentity struct {
	SaveName    string         `json:"saveName,omitempty"`
	GameID      string         `json:"gameId"`
	Extra       map[string]any `json:"extra,omitempty"`
	DisplayName string         `json:"displayName,omitempty"`
}
