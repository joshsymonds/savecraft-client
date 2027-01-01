package pluginmgr

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
	"github.com/joshsymonds/savecraft-client/internal/signing"
)

// --- Fakes ---

type fakeRegistry struct {
	key      ed25519.PrivateKey
	manifest map[string]PluginInfo
	files    map[string][]byte
	fetchErr error
}

func (r *fakeRegistry) FetchManifest(
	_ context.Context,
) (map[string]PluginInfo, error) {
	if r.fetchErr != nil {
		return nil, r.fetchErr
	}
	if r.key == nil {
		return r.manifest, nil
	}
	body, err := json.Marshal(map[string]map[string]PluginInfo{"plugins": r.manifest})
	if err != nil {
		return nil, err
	}
	pub, ok := r.key.Public().(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("invalid fixture key")
	}
	return ParseSignedManifest(pub, body, signing.Sign(r.key, body))
}

func (r *fakeRegistry) Download(
	_ context.Context, url string,
) ([]byte, error) {
	data, ok := r.files[url]
	if !ok {
		return nil, fmt.Errorf("not found: %s", url)
	}
	return data, nil
}

type fakeLoader struct {
	loaded      []string
	loadedBytes map[string][][]byte
	loadErr     map[string]error
	mu          sync.Mutex
}

func (l *fakeLoader) LoadPluginWithCommit(
	_ context.Context, gameID string, wasm, _ []byte, commit func() error,
) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loaded = append(l.loaded, gameID)
	if l.loadedBytes == nil {
		l.loadedBytes = make(map[string][][]byte)
	}
	l.loadedBytes[gameID] = append(l.loadedBytes[gameID], append([]byte(nil), wasm...))
	if l.loadErr != nil {
		if err, ok := l.loadErr[gameID]; ok {
			return err
		}
	}
	if commit != nil {
		return commit()
	}
	return nil
}

type countingRegistry struct {
	fakeRegistry
	fetchCount    int
	downloadCount int
}

func (r *countingRegistry) FetchManifest(
	ctx context.Context,
) (map[string]PluginInfo, error) {
	r.fetchCount++
	return r.fakeRegistry.FetchManifest(ctx)
}

func (r *countingRegistry) Download(
	ctx context.Context, url string,
) ([]byte, error) {
	r.downloadCount++
	return r.fakeRegistry.Download(ctx, url)
}

// --- Helpers ---

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(
		os.Stderr, &slog.HandlerOptions{Level: slog.LevelError},
	))
}

func warningLogger(output *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(
		output, &slog.HandlerOptions{Level: slog.LevelWarn},
	))
}

func generateTestKeys(
	t *testing.T,
) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := signing.GenerateKeypair()
	if err != nil {
		t.Fatalf("generate keypair: %v", err)
	}
	return pub, priv
}

func signAndHash(
	t *testing.T, priv ed25519.PrivateKey, data []byte,
) (sig []byte, hash string) {
	t.Helper()
	sig = signing.Sign(priv, data)
	h := sha256.Sum256(data)
	return sig, fmt.Sprintf("%x", h)
}

// writeSignedLocal writes parser.wasm and a matching parser.wasm.sig into
// gameDir (a local plugin dir). Local plugins must be signed (finding 1.2).
func writeSignedLocal(
	t *testing.T, gameDir string, priv ed25519.PrivateKey, wasm []byte,
) {
	t.Helper()
	if err := os.MkdirAll(gameDir, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", gameDir, err)
	}
	wasmPath := filepath.Join(gameDir, "parser.wasm")
	if err := os.WriteFile(wasmPath, wasm, 0o600); err != nil {
		t.Fatalf("write %s: %v", wasmPath, err)
	}
	if err := os.WriteFile(wasmPath+".sig", signing.Sign(priv, wasm), 0o600); err != nil {
		t.Fatalf("write %s.sig: %v", wasmPath, err)
	}
}

const pluginURL = "https://example.com/plugins/d2r/parser.wasm"

// TestEnsurePlugin_NilKeyFailsClosed proves a nil public key is NOT a skip:
// a correctly-signed remote plugin is still rejected because verification
// runs unconditionally and fails closed on an absent key (epic R3).
func TestEnsurePlugin_NilKeyFailsClosed(t *testing.T) {
	_, priv := generateTestKeys(t)
	wasm := []byte("signed remote wasm")
	sig, hash := signAndHash(t, priv, wasm)

	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			"d2r": {GameID: "d2r", Version: "1.0.0", SHA256: hash, URL: pluginURL},
		},
		files: map[string][]byte{
			pluginURL:          wasm,
			pluginURL + ".sig": sig,
		},
	}

	mgr := NewManager(reg, NewCache(t.TempDir()), &fakeLoader{}, nil, testLogger())
	err := mgr.EnsurePlugin(context.Background(), "d2r")
	if err == nil {
		t.Fatal("expected fail-closed with a nil public key, got nil error")
	}
	if !strings.Contains(err.Error(), "verify") {
		t.Errorf("error = %v, want a verification failure", err)
	}
}

// --- Tests ---

func TestEnsurePlugin_DownloadVerifyCache(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("fake wasm binary")
	sig, hash := signAndHash(t, priv, wasm)

	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			"d2r": {
				GameID:  "d2r",
				Version: "1.0.0",
				SHA256:  hash,
				URL:     pluginURL,
			},
		},
		files: map[string][]byte{
			pluginURL:          wasm,
			pluginURL + ".sig": sig,
		},
	}

	cacheDir := t.TempDir()
	cache := NewCache(cacheDir)
	loader := &fakeLoader{}

	mgr := NewManager(reg, cache, loader, pub, testLogger())
	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err != nil {
		t.Fatalf("EnsurePlugin: %v", err)
	}

	// Loader should have loaded the plugin.
	loader.mu.Lock()
	loaded := append([]string{}, loader.loaded...)
	loader.mu.Unlock()
	if len(loaded) != 1 || loaded[0] != "d2r" {
		t.Errorf("loaded = %v, want [d2r]", loaded)
	}

	// Cache should have the plugin.
	if !cache.HasVersion("d2r", "1.0.0") {
		t.Error("cache does not have version 1.0.0")
	}
}

func TestEnsurePlugin_CacheHit(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("cached wasm")
	sig, hash := signAndHash(t, priv, wasm)

	cacheDir := t.TempDir()
	cache := NewCache(cacheDir)
	if err := cache.Write("d2r", "1.0.0", wasm, sig); err != nil {
		t.Fatalf("cache write: %v", err)
	}

	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			"d2r": {
				GameID:  "d2r",
				Version: "1.0.0",
				SHA256:  hash,
				URL:     pluginURL,
			},
		},
		// No files — download should not be called.
	}

	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err != nil {
		t.Fatalf("EnsurePlugin: %v", err)
	}

	loader.mu.Lock()
	loaded := append([]string{}, loader.loaded...)
	loader.mu.Unlock()
	if len(loaded) != 1 || loaded[0] != "d2r" {
		t.Errorf("loaded = %v, want [d2r]", loaded)
	}
}

func TestEnsurePlugin_LocalOverride(t *testing.T) {
	localDir := t.TempDir()
	pub, priv := generateTestKeys(t)
	writeSignedLocal(t, filepath.Join(localDir, "d2r"), priv, []byte("local wasm"))

	loader := &fakeLoader{}
	mgr := NewManager(
		nil, NewCache(t.TempDir()), loader, pub, testLogger(),
	)
	mgr.SetLocalDir(localDir)

	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err != nil {
		t.Fatalf("EnsurePlugin: %v", err)
	}

	loader.mu.Lock()
	loaded := append([]string{}, loader.loaded...)
	loader.mu.Unlock()
	if len(loaded) != 1 || loaded[0] != "d2r" {
		t.Errorf("loaded = %v, want [d2r]", loaded)
	}
}

func TestEnsurePlugin_LocalOverrideMultipleGames(t *testing.T) {
	localDir := t.TempDir()
	pub, priv := generateTestKeys(t)
	for _, gameID := range []string{"d2r", "rimworld"} {
		writeSignedLocal(t, filepath.Join(localDir, gameID), priv, []byte("local wasm "+gameID))
	}

	loader := &fakeLoader{}
	mgr := NewManager(nil, NewCache(t.TempDir()), loader, pub, testLogger())
	mgr.SetLocalDir(localDir)

	for _, gameID := range []string{"d2r", "rimworld"} {
		if err := mgr.EnsurePlugin(context.Background(), gameID); err != nil {
			t.Fatalf("EnsurePlugin(%s): %v", gameID, err)
		}
	}

	loader.mu.Lock()
	loaded := append([]string{}, loader.loaded...)
	loader.mu.Unlock()
	if len(loaded) != 2 {
		t.Fatalf("loaded = %v, want 2 plugins", loaded)
	}
	// Both should have been loaded from local dir.
	got := map[string]bool{}
	for _, g := range loaded {
		got[g] = true
	}
	if !got["d2r"] || !got["rimworld"] {
		t.Errorf("loaded = %v, want d2r and rimworld", loaded)
	}
}

func TestEnsurePlugin_LocalOverrideFallthrough(t *testing.T) {
	// localDir has d2r but not rimworld — rimworld should fall through to remote.
	localDir := t.TempDir()
	pub, priv := generateTestKeys(t)
	writeSignedLocal(t, filepath.Join(localDir, "d2r"), priv, []byte("local d2r"))

	remoteWasm := []byte("remote rimworld")
	remoteSig := signing.Sign(priv, remoteWasm)
	hash := sha256.Sum256(remoteWasm)

	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			"rimworld": {
				GameID:  "rimworld",
				Version: "1.0.0",
				SHA256:  fmt.Sprintf("%x", hash),
				URL:     pluginURL,
			},
		},
		files: map[string][]byte{
			pluginURL:          remoteWasm,
			pluginURL + ".sig": remoteSig,
		},
	}

	loader := &fakeLoader{}
	mgr := NewManager(reg, NewCache(t.TempDir()), loader, pub, testLogger())
	mgr.SetLocalDir(localDir)

	// d2r loads from local (signed); rimworld falls through to remote.
	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err != nil {
		t.Fatalf("EnsurePlugin(d2r): %v", err)
	}
	if err := mgr.EnsurePlugin(context.Background(), "rimworld"); err != nil {
		t.Fatalf("EnsurePlugin(rimworld): %v", err)
	}

	loader.mu.Lock()
	loaded := append([]string{}, loader.loaded...)
	loader.mu.Unlock()
	got := map[string]bool{}
	for _, g := range loaded {
		got[g] = true
	}
	if !got["d2r"] || !got["rimworld"] {
		t.Errorf("loaded = %v, want both d2r and rimworld", loaded)
	}
}

func TestEnsurePlugin_BadSignature(t *testing.T) {
	pub, _ := generateTestKeys(t)
	wasm := []byte("some wasm")
	badSig := make([]byte, ed25519.SignatureSize)

	hash := sha256.Sum256(wasm)
	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			"d2r": {
				GameID:  "d2r",
				Version: "1.0.0",
				SHA256:  fmt.Sprintf("%x", hash),
				URL:     pluginURL,
			},
		},
		files: map[string][]byte{
			pluginURL:          wasm,
			pluginURL + ".sig": badSig,
		},
	}

	loader := &fakeLoader{}
	mgr := NewManager(
		reg, NewCache(t.TempDir()), loader, pub, testLogger(),
	)
	err := mgr.EnsurePlugin(context.Background(), "d2r")
	if err == nil {
		t.Fatal("expected error for bad signature")
	}

	loader.mu.Lock()
	loaded := append([]string{}, loader.loaded...)
	loader.mu.Unlock()
	if len(loaded) != 0 {
		t.Errorf(
			"should not have loaded plugin with bad signature, loaded = %v",
			loaded,
		)
	}
}

func TestEnsurePlugin_SHA256Mismatch(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("some wasm")
	sig := signing.Sign(priv, wasm)

	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			"d2r": {
				GameID:  "d2r",
				Version: "1.0.0",
				SHA256:  "wrong_hash",
				URL:     pluginURL,
			},
		},
		files: map[string][]byte{
			pluginURL:          wasm,
			pluginURL + ".sig": sig,
		},
	}

	loader := &fakeLoader{}
	mgr := NewManager(
		reg, NewCache(t.TempDir()), loader, pub, testLogger(),
	)
	err := mgr.EnsurePlugin(context.Background(), "d2r")
	if err == nil {
		t.Fatal("expected error for sha256 mismatch")
	}
}

func TestEnsurePlugin_UnknownGame(t *testing.T) {
	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{},
	}

	mgr := NewManager(
		reg, NewCache(t.TempDir()), &fakeLoader{}, nil, testLogger(),
	)
	err := mgr.EnsurePlugin(context.Background(), "unknown")
	if err == nil {
		t.Fatal("expected error for unknown game")
	}
}

func TestEnsurePlugin_ManifestFetchError(t *testing.T) {
	reg := &fakeRegistry{
		fetchErr: fmt.Errorf("connection refused"),
	}

	mgr := NewManager(
		reg, NewCache(t.TempDir()), &fakeLoader{}, nil, testLogger(),
	)
	err := mgr.EnsurePlugin(context.Background(), "d2r")
	if err == nil {
		t.Fatal("expected error when manifest fetch fails")
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("error = %v, want to contain 'connection refused'", err)
	}
}

func TestEnsurePlugin_DownloadError(t *testing.T) {
	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			"d2r": {
				GameID:  "d2r",
				Version: "1.0.0",
				SHA256:  "abc",
				URL:     pluginURL,
			},
		},
		// No files — download will fail.
	}

	loader := &fakeLoader{}
	mgr := NewManager(
		reg, NewCache(t.TempDir()), loader, nil, testLogger(),
	)
	err := mgr.EnsurePlugin(context.Background(), "d2r")
	if err == nil {
		t.Fatal("expected error when download fails")
	}

	loader.mu.Lock()
	loaded := append([]string{}, loader.loaded...)
	loader.mu.Unlock()
	if len(loaded) != 0 {
		t.Errorf("should not have loaded plugin on download failure, loaded = %v", loaded)
	}
}

func TestEnsurePlugin_LoaderError(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("loader fail wasm")
	sig, hash := signAndHash(t, priv, wasm)

	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			"d2r": {
				GameID:  "d2r",
				Version: "1.0.0",
				SHA256:  hash,
				URL:     pluginURL,
			},
		},
		files: map[string][]byte{
			pluginURL:          wasm,
			pluginURL + ".sig": sig,
		},
	}

	loader := &fakeLoader{
		loadErr: map[string]error{"d2r": fmt.Errorf("compilation failed")},
	}
	dir := t.TempDir()
	cache := NewCache(dir)
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	err := mgr.EnsurePlugin(t.Context(), "d2r")
	if err == nil || !strings.Contains(err.Error(), "compilation failed") {
		t.Fatalf("error = %v, want compilation failure", err)
	}
	if err := CheckCacheContents(dir); err != nil {
		t.Fatalf("failed install blocks reinstall: %v", err)
	}
	loader.loadErr = nil
	if err := mgr.EnsurePlugin(t.Context(), "d2r"); err != nil || !cache.HasVersion("d2r", "1.0.0") {
		t.Fatalf("retry failed: %v", err)
	}
}

// evolvingRegistry returns an empty manifest on the first call, then includes
// the game on subsequent calls — simulating a plugin deployed after daemon start.
type evolvingRegistry struct {
	calls    int
	manifest map[string]PluginInfo
	files    map[string][]byte
	mu       sync.Mutex
}

func (r *evolvingRegistry) FetchManifest(_ context.Context) (map[string]PluginInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.calls == 1 {
		return map[string]PluginInfo{}, nil
	}
	return r.manifest, nil
}

func (r *evolvingRegistry) Download(_ context.Context, url string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	data, ok := r.files[url]
	if !ok {
		return nil, fmt.Errorf("not found: %s", url)
	}
	return data, nil
}

func TestEnsurePlugin_RefetchesManifestForUnknownGame(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("clair obscur wasm")
	sig, hash := signAndHash(t, priv, wasm)

	reg := &evolvingRegistry{
		manifest: map[string]PluginInfo{
			"clair-obscur": {
				GameID:  "clair-obscur",
				Version: "1.0.0",
				SHA256:  hash,
				URL:     pluginURL,
			},
		},
		files: map[string][]byte{
			pluginURL:          wasm,
			pluginURL + ".sig": sig,
		},
	}

	loader := &fakeLoader{}
	mgr := NewManager(reg, NewCache(t.TempDir()), loader, pub, testLogger())

	// First call: manifest is empty, but re-fetch finds the game.
	err := mgr.EnsurePlugin(context.Background(), "clair-obscur")
	if err != nil {
		t.Fatalf("expected success after manifest re-fetch, got: %v", err)
	}

	reg.mu.Lock()
	calls := reg.calls
	reg.mu.Unlock()
	if calls != 2 {
		t.Errorf("expected 2 manifest fetches (initial + re-fetch), got %d", calls)
	}

	loader.mu.Lock()
	loaded := append([]string{}, loader.loaded...)
	loader.mu.Unlock()
	if len(loaded) != 1 || loaded[0] != "clair-obscur" {
		t.Errorf("expected [clair-obscur] loaded, got %v", loaded)
	}
}

func TestEnsurePlugin_RefetchStillFailsForUnknownGame(t *testing.T) {
	// evolvingRegistry always returns empty — game is permanently unknown.
	reg := &evolvingRegistry{
		manifest: map[string]PluginInfo{},
		files:    map[string][]byte{},
	}

	loader := &fakeLoader{}
	mgr := NewManager(reg, NewCache(t.TempDir()), loader, nil, testLogger())

	err := mgr.EnsurePlugin(context.Background(), "nonexistent")
	if err == nil {
		t.Fatal("expected error for permanently unknown game")
	}
	if !strings.Contains(err.Error(), "unknown plugin") {
		t.Errorf("error = %v, want to contain 'unknown plugin'", err)
	}

	reg.mu.Lock()
	calls := reg.calls
	reg.mu.Unlock()
	// Initial fetch (empty) + re-fetch (still empty) = 2 calls.
	if calls != 2 {
		t.Errorf("expected 2 manifest fetches, got %d", calls)
	}
}

func TestEnsurePlugin_LocalOverrideWithSig(t *testing.T) {
	pub, priv := generateTestKeys(t)
	localDir := t.TempDir()
	gameDir := filepath.Join(localDir, "d2r")
	if err := os.MkdirAll(gameDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wasm := []byte("local wasm with sig")
	sig := signing.Sign(priv, wasm)

	wasmPath := filepath.Join(gameDir, "parser.wasm")
	sigPath := filepath.Join(gameDir, "parser.wasm.sig")
	if err := os.WriteFile(wasmPath, wasm, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sigPath, sig, 0o600); err != nil {
		t.Fatal(err)
	}

	loader := &fakeLoader{}
	mgr := NewManager(
		&fakeRegistry{manifest: map[string]PluginInfo{}}, NewCache(t.TempDir()), loader, pub, testLogger(),
	)
	mgr.SetLocalDir(localDir)

	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err != nil {
		t.Fatalf("EnsurePlugin: %v", err)
	}

	// A known WASM hash cannot stand in for a valid signature on reconnect.
	if err := os.WriteFile(sigPath, signing.Sign(priv, []byte("other parser")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mgr.EnsurePlugin(t.Context(), "d2r"); err == nil {
		t.Fatal("unchanged override accepted a mismatched signature")
	}

	if updates, err := mgr.CheckForUpdates(t.Context()); err == nil || !strings.Contains(err.Error(), "d2r") ||
		len(updates) != 0 {
		t.Fatalf("check accepted mismatched local signature: %v %v", updates, err)
	}
	if err := os.WriteFile(sigPath, sig, 0o600); err != nil {
		t.Fatal(err)
	}
	if updates, err := mgr.CheckForUpdates(t.Context()); err != nil || len(updates) != 0 {
		t.Fatalf("signature repair changed the active parser: %v %v", updates, err)
	}

	loader.mu.Lock()
	loaded := append([]string{}, loader.loaded...)
	loader.mu.Unlock()
	if len(loaded) != 1 || loaded[0] != "d2r" {
		t.Errorf("loaded = %v, want [d2r]", loaded)
	}
}

func TestEnsurePlugin_LocalOverrideBadSig(t *testing.T) {
	pub, _ := generateTestKeys(t)
	localDir := t.TempDir()
	gameDir := filepath.Join(localDir, "d2r")
	if err := os.MkdirAll(gameDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wasm := []byte("local wasm bad sig")
	badSig := make([]byte, ed25519.SignatureSize)

	wasmPath := filepath.Join(gameDir, "parser.wasm")
	sigPath := filepath.Join(gameDir, "parser.wasm.sig")
	if err := os.WriteFile(wasmPath, wasm, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sigPath, badSig, 0o600); err != nil {
		t.Fatal(err)
	}

	loader := &fakeLoader{}
	mgr := NewManager(
		nil, NewCache(t.TempDir()), loader, pub, testLogger(),
	)
	mgr.SetLocalDir(localDir)

	err := mgr.EnsurePlugin(context.Background(), "d2r")
	if err == nil {
		t.Fatal("expected error for bad local sig")
	}

	loader.mu.Lock()
	loaded := append([]string{}, loader.loaded...)
	loader.mu.Unlock()
	if len(loaded) != 0 {
		t.Errorf("should not have loaded, loaded = %v", loaded)
	}
}

func TestCheckForUpdates_NoExistingCache(t *testing.T) {
	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			"d2r": {
				GameID:  "d2r",
				Version: "1.0.0",
				SHA256:  "abc",
				URL:     pluginURL,
			},
		},
	}

	mgr := NewManager(
		reg, NewCache(t.TempDir()), &fakeLoader{}, nil, testLogger(),
	)
	updated, err := mgr.CheckForUpdates(context.Background())
	if err != nil {
		t.Fatalf("CheckForUpdates: %v", err)
	}
	if len(updated) != 0 {
		t.Errorf("updated = %v, want empty (no cached plugins)", updated)
	}
}

func TestCheckForUpdates_UpToDate(t *testing.T) {
	cacheDir := t.TempDir()
	cache := NewCache(cacheDir)
	if err := cache.Write("d2r", "1.0.0", []byte("w"), []byte("s")); err != nil {
		t.Fatal(err)
	}

	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			"d2r": {
				GameID:  "d2r",
				Version: "1.0.0",
				SHA256:  "abc",
				URL:     pluginURL,
			},
		},
	}

	mgr := NewManager(
		reg, cache, &fakeLoader{}, nil, testLogger(),
	)
	updated, err := mgr.CheckForUpdates(context.Background())
	if err != nil {
		t.Fatalf("CheckForUpdates: %v", err)
	}
	if len(updated) != 0 {
		t.Errorf("updated = %v, want empty (already up to date)", updated)
	}
}

func TestCheckForUpdates_ManifestFetchError(t *testing.T) {
	reg := &fakeRegistry{
		fetchErr: fmt.Errorf("network error"),
	}

	mgr := NewManager(
		reg, NewCache(t.TempDir()), &fakeLoader{}, nil, testLogger(),
	)
	_, err := mgr.CheckForUpdates(context.Background())
	if err == nil {
		t.Fatal("expected error when manifest fetch fails")
	}
}

type updateRegistry struct {
	fakeRegistry
	requests    []string
	downloadErr error
}

func (r *updateRegistry) Download(ctx context.Context, url string) ([]byte, error) {
	r.requests = append(r.requests, url)
	data, err := r.fakeRegistry.Download(ctx, url)
	r.downloadErr = err
	return data, err
}

func TestCheckForUpdates_ColdUpdateFailure(t *testing.T) {
	pub, priv := generateTestKeys(t)
	old, next := []byte("old wasm"), []byte("new wasm v2")
	oldSig := signing.Sign(priv, old)
	nextSig, hash := signAndHash(t, priv, next)
	const sigURL = pluginURL + ".sig"
	both := []string{pluginURL, sigURL}
	rejected := errors.New("loader rejected v2")

	for _, tc := range []struct {
		name         string
		missing      string
		badSignature bool
		loadErr      error
		wantRequests []string
	}{
		{name: "DownloadFailure", missing: pluginURL, wantRequests: []string{pluginURL}},
		{name: "UpdateSigDownloadFailure", missing: sigURL, wantRequests: both},
		{name: "UpdateVerificationFailure", badSignature: true, wantRequests: both},
		{name: "LoaderFailure", loadErr: rejected, wantRequests: both},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cache := NewCache(dir)
			if err := cache.Write("d2r", "1.0.0", old, oldSig); err != nil {
				t.Fatal(err)
			}
			reg := &updateRegistry{fakeRegistry: fakeRegistry{
				manifest: map[string]PluginInfo{
					"d2r": {GameID: "d2r", Version: "2.0.0", SHA256: hash, URL: pluginURL},
				},
				files: map[string][]byte{pluginURL: next, sigURL: nextSig},
			}}
			delete(reg.files, tc.missing)
			if tc.badSignature {
				reg.files[sigURL] = make([]byte, ed25519.SignatureSize)
			}
			loader := &fakeLoader{}
			if tc.loadErr != nil {
				loader.loadErr = map[string]error{"d2r": tc.loadErr}
			}
			mgr := NewManager(reg, cache, loader, pub, testLogger())
			updated, err := mgr.CheckForUpdates(t.Context())
			var failure *UpdateError
			if !errors.As(err, &failure) || !strings.Contains(err.Error(), "d2r") ||
				!slices.Equal(failure.FailedGames(), []string{"d2r"}) {
				t.Fatalf("expected d2r update failure, got %v", err)
			}
			if len(updated) != 0 || len(mgr.active) != 0 {
				t.Errorf("unexpected activations %v, active %v", updated, mgr.active)
			}
			if !slices.Equal(reg.requests, tc.wantRequests) {
				t.Errorf("downloads = %v, want %v", reg.requests, tc.wantRequests)
			}
			causes := failure.Unwrap()
			if len(causes) != 1 {
				t.Fatalf("expected one cause, got %v", causes)
			}
			switch {
			case tc.missing != "":
				if reg.downloadErr == nil || !errors.Is(err, reg.downloadErr) {
					t.Errorf("cause = %v, want download failure for %s", causes, tc.missing)
				}
			case tc.badSignature:
				// signing.Verify returns a fresh error for each invalid signature.
				if cause := errors.Unwrap(causes[0]); cause == nil || cause.Error() != "signature verification failed" {
					t.Errorf("expected signature verification cause, got %v", causes)
				}
			case tc.loadErr != nil:
				if !errors.Is(err, tc.loadErr) {
					t.Errorf("cause = %v, want %v", causes, tc.loadErr)
				}
			}
			if tc.loadErr != nil {
				loads := loader.loadedBytes["d2r"]
				if len(loader.loaded) != 1 || len(loads) != 1 || !bytes.Equal(loads[0], next) {
					t.Errorf("expected one d2r v2 load, got %q", loader.loadedBytes)
				}
			} else if len(loader.loaded) != 0 {
				t.Errorf("unexpected loader calls: %v", loader.loaded)
			}
			wasm, sig, version, readErr := NewCache(dir).Read("d2r")
			if readErr != nil || version != "1.0.0" || !bytes.Equal(wasm, old) || !bytes.Equal(sig, oldSig) {
				t.Errorf("expected intact signed v1, got version %q, wasm %q, signature %x, error %v",
					version, wasm, sig, readErr)
			}
		})
	}
}

func TestManifests_FetchesAndCaches(t *testing.T) {
	manifest := map[string]PluginInfo{
		"d2r": {
			GameID:  "d2r",
			Name:    "Diablo II: Resurrected",
			Version: "1.0.0",
			SHA256:  "abc",
			URL:     pluginURL,
			DefaultPaths: map[string]string{
				"linux": "~/Games/d2r",
			},
			FileExtensions: []string{".d2s"},
		},
	}

	reg := &countingRegistry{
		fakeRegistry: fakeRegistry{manifest: manifest},
	}

	mgr := NewManager(
		reg, NewCache(t.TempDir()), &fakeLoader{}, nil, testLogger(),
	)

	// First call should fetch.
	got, err := mgr.Manifests(context.Background())
	if err != nil {
		t.Fatalf("Manifests: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d plugins, want 1", len(got))
	}
	if got["d2r"].Name != "Diablo II: Resurrected" {
		t.Errorf("name = %q", got["d2r"].Name)
	}
	if reg.fetchCount != 1 {
		t.Errorf("fetchCount = %d after first call, want 1", reg.fetchCount)
	}

	// Second call should return cached (no additional fetch).
	got2, err := mgr.Manifests(context.Background())
	if err != nil {
		t.Fatalf("Manifests (cached): %v", err)
	}
	if len(got2) != 1 {
		t.Fatalf("cached got %d plugins, want 1", len(got2))
	}
	if reg.fetchCount != 1 {
		t.Errorf("fetchCount = %d after second call, want 1 (should be cached)", reg.fetchCount)
	}
}

func TestEnsurePlugin_SHA256MatchSkipsDownload(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("same wasm binary")
	sig, hash := signAndHash(t, priv, wasm)

	cacheDir := t.TempDir()
	cache := NewCache(cacheDir)
	// Cache with old version but same wasm content.
	if err := cache.Write("d2r", "1.0.0", wasm, sig); err != nil {
		t.Fatalf("cache write: %v", err)
	}

	reg := &countingRegistry{
		fakeRegistry: fakeRegistry{
			manifest: map[string]PluginInfo{
				"d2r": {
					GameID:  "d2r",
					Version: "2.0.0",
					SHA256:  hash, // Same hash as cached wasm.
					URL:     pluginURL,
				},
			},
			// No files — download should not be called.
		},
	}

	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err != nil {
		t.Fatalf("EnsurePlugin: %v", err)
	}

	// Should not have downloaded anything.
	if reg.downloadCount != 0 {
		t.Errorf("downloadCount = %d, want 0 (SHA256 matched)", reg.downloadCount)
	}

	// Plugin should have been loaded.
	loader.mu.Lock()
	loaded := append([]string{}, loader.loaded...)
	loader.mu.Unlock()
	if len(loaded) != 1 || loaded[0] != "d2r" {
		t.Errorf("loaded = %v, want [d2r]", loaded)
	}

	// Cache version should be updated.
	if !cache.HasVersion("d2r", "2.0.0") {
		t.Error("cache should have version 2.0.0 after SHA256 match")
	}
}

func TestEnsurePlugin_SHA256MismatchDownloads(t *testing.T) {
	pub, priv := generateTestKeys(t)
	oldWasm := []byte("old wasm binary")
	oldSig := signing.Sign(priv, oldWasm)

	newWasm := []byte("new wasm binary")
	newSig, newHash := signAndHash(t, priv, newWasm)

	cacheDir := t.TempDir()
	cache := NewCache(cacheDir)
	if err := cache.Write("d2r", "1.0.0", oldWasm, oldSig); err != nil {
		t.Fatalf("cache write: %v", err)
	}

	reg := &countingRegistry{
		fakeRegistry: fakeRegistry{
			manifest: map[string]PluginInfo{
				"d2r": {
					GameID:  "d2r",
					Version: "2.0.0",
					SHA256:  newHash, // Different hash.
					URL:     pluginURL,
				},
			},
			files: map[string][]byte{
				pluginURL:          newWasm,
				pluginURL + ".sig": newSig,
			},
		},
	}

	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err != nil {
		t.Fatalf("EnsurePlugin: %v", err)
	}

	// Should have downloaded (2 calls: wasm + sig).
	if reg.downloadCount != 2 {
		t.Errorf("downloadCount = %d, want 2 (SHA256 mismatch)", reg.downloadCount)
	}

	// Plugin should have been loaded.
	loader.mu.Lock()
	loaded := append([]string{}, loader.loaded...)
	loader.mu.Unlock()
	if len(loaded) != 1 || loaded[0] != "d2r" {
		t.Errorf("loaded = %v, want [d2r]", loaded)
	}

	// Cache should have new version.
	if !cache.HasVersion("d2r", "2.0.0") {
		t.Error("cache should have version 2.0.0 after download")
	}
}

func TestCheckForUpdates_SHA256MatchSkipsDownload(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("same wasm binary")
	sig := signing.Sign(priv, wasm)
	h := sha256.Sum256(wasm)
	hash := fmt.Sprintf("%x", h)

	cacheDir := t.TempDir()
	cache := NewCache(cacheDir)
	if err := cache.Write("d2r", "1.0.0", wasm, sig); err != nil {
		t.Fatalf("cache write: %v", err)
	}

	reg := &countingRegistry{
		fakeRegistry: fakeRegistry{
			manifest: map[string]PluginInfo{
				"d2r": {
					GameID:  "d2r",
					Version: "2.0.0",
					SHA256:  hash, // Same hash.
					URL:     pluginURL,
				},
			},
			// No files — download should not be called.
		},
	}

	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	updated, err := mgr.CheckForUpdates(context.Background())
	if err != nil {
		t.Fatalf("CheckForUpdates: %v", err)
	}

	// Should not have downloaded anything.
	if reg.downloadCount != 0 {
		t.Errorf("downloadCount = %d, want 0 (SHA256 matched)", reg.downloadCount)
	}

	// Should not be in updated list (no actual binary change).
	if len(updated) != 0 {
		t.Errorf("updated = %v, want empty (binary unchanged)", updated)
	}

	// Version should be updated in cache.
	if !cache.HasVersion("d2r", "2.0.0") {
		t.Error("cache should have version 2.0.0 after SHA256 match")
	}
}

func TestCheckForUpdates_SHA256MismatchDownloads(t *testing.T) {
	pub, priv := generateTestKeys(t)
	oldWasm := []byte("old wasm binary")
	oldSig := signing.Sign(priv, oldWasm)

	newWasm := []byte("new wasm binary")
	newSig, newHash := signAndHash(t, priv, newWasm)

	cacheDir := t.TempDir()
	cache := NewCache(cacheDir)
	if err := cache.Write("d2r", "1.0.0", oldWasm, oldSig); err != nil {
		t.Fatalf("cache write: %v", err)
	}

	reg := &countingRegistry{
		fakeRegistry: fakeRegistry{
			manifest: map[string]PluginInfo{
				"d2r": {
					GameID:  "d2r",
					Version: "2.0.0",
					SHA256:  newHash, // Different hash.
					URL:     pluginURL,
				},
			},
			files: map[string][]byte{
				pluginURL:          newWasm,
				pluginURL + ".sig": newSig,
			},
		},
	}

	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	updated, err := mgr.CheckForUpdates(context.Background())
	if err != nil {
		t.Fatalf("CheckForUpdates: %v", err)
	}

	// Should have downloaded.
	if reg.downloadCount != 2 {
		t.Errorf("downloadCount = %d, want 2 (SHA256 mismatch)", reg.downloadCount)
	}

	// Should be in updated list.
	if len(updated) != 1 || updated[0].GameID != "d2r" {
		t.Errorf("updated = %v, want [d2r]", updated)
	}

	// Cache should have new version.
	if !cache.HasVersion("d2r", "2.0.0") {
		t.Error("cache should have version 2.0.0 after download")
	}
}

func TestCheckForUpdates_LocalPluginChanged(t *testing.T) {
	localDir := t.TempDir()
	gameDir := filepath.Join(localDir, "d2r")
	pub, priv := generateTestKeys(t)
	writeSignedLocal(t, gameDir, priv, []byte("local wasm v1"))

	loader := &fakeLoader{}
	mgr := NewManager(nil, NewCache(t.TempDir()), loader, pub, testLogger())
	mgr.SetLocalDir(localDir)

	// Initial load via EnsurePlugin.
	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err != nil {
		t.Fatalf("EnsurePlugin: %v", err)
	}

	// Change the WASM on disk (re-signed, as a real dev workflow would).
	writeSignedLocal(t, gameDir, priv, []byte("local wasm v2 changed"))

	// CheckForUpdates should detect the change and reload.
	updated, err := mgr.CheckForUpdates(context.Background())
	if err != nil {
		t.Fatalf("CheckForUpdates: %v", err)
	}

	if len(updated) != 1 || updated[0].GameID != "d2r" {
		t.Errorf("updated = %v, want [d2r]", updated)
	}

	// Should have loaded twice total: once from EnsurePlugin, once from CheckForUpdates.
	loader.mu.Lock()
	loaded := append([]string{}, loader.loaded...)
	loader.mu.Unlock()
	d2rLoads := 0
	for _, g := range loaded {
		if g == "d2r" {
			d2rLoads++
		}
	}
	if d2rLoads != 2 {
		t.Errorf("d2r load count = %d, want 2", d2rLoads)
	}
}

func TestCheckForUpdates_LocalPluginUnchanged(t *testing.T) {
	localDir := t.TempDir()
	pub, priv := generateTestKeys(t)
	writeSignedLocal(t, filepath.Join(localDir, "d2r"), priv, []byte("local wasm unchanged"))

	loader := &fakeLoader{}
	mgr := NewManager(nil, NewCache(t.TempDir()), loader, pub, testLogger())
	mgr.SetLocalDir(localDir)

	// Initial load.
	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err != nil {
		t.Fatalf("EnsurePlugin: %v", err)
	}

	// CheckForUpdates with unchanged file should NOT reload.
	updated, err := mgr.CheckForUpdates(context.Background())
	if err != nil {
		t.Fatalf("CheckForUpdates: %v", err)
	}

	if len(updated) != 0 {
		t.Errorf("updated = %v, want empty (unchanged)", updated)
	}

	// Only one load total (the initial EnsurePlugin).
	loader.mu.Lock()
	loaded := append([]string{}, loader.loaded...)
	loader.mu.Unlock()
	d2rLoads := 0
	for _, g := range loaded {
		if g == "d2r" {
			d2rLoads++
		}
	}
	if d2rLoads != 1 {
		t.Errorf("d2r load count = %d, want 1 (no reload for unchanged)", d2rLoads)
	}
}

func TestCheckForUpdates_LocalAndRemoteMixed(t *testing.T) {
	// d2r is local, rimworld is remote. Both should be checked.
	localDir := t.TempDir()
	gameDir := filepath.Join(localDir, "d2r")
	pub, priv := generateTestKeys(t)
	writeSignedLocal(t, gameDir, priv, []byte("local d2r v1"))

	remoteWasm := []byte("remote rimworld")
	remoteSig := signing.Sign(priv, remoteWasm)
	hash := sha256.Sum256(remoteWasm)
	remoteWasm2 := []byte("remote rimworld v2")
	remoteSig2 := signing.Sign(priv, remoteWasm2)
	hash2 := sha256.Sum256(remoteWasm2)

	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			"rimworld": {
				GameID:  "rimworld",
				Version: "1.0.0",
				SHA256:  fmt.Sprintf("%x", hash),
				URL:     pluginURL,
			},
		},
		files: map[string][]byte{
			pluginURL:          remoteWasm,
			pluginURL + ".sig": remoteSig,
		},
	}

	loader := &fakeLoader{}
	cache := NewCache(t.TempDir())

	// One manager with the real key. Local d2r is signed (a missing local
	// .sig is now fatal — finding 1.2); remote rimworld is signed and verified.
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	mgr.SetLocalDir(localDir)

	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err != nil {
		t.Fatalf("EnsurePlugin(d2r): %v", err)
	}
	if err := mgr.EnsurePlugin(context.Background(), "rimworld"); err != nil {
		t.Fatalf("EnsurePlugin(rimworld): %v", err)
	}

	// Change local d2r (re-signed), update remote rimworld manifest.
	writeSignedLocal(t, gameDir, priv, []byte("local d2r v2"))
	reg.manifest["rimworld"] = PluginInfo{
		GameID:  "rimworld",
		Version: "2.0.0",
		SHA256:  fmt.Sprintf("%x", hash2),
		URL:     pluginURL,
	}
	reg.files[pluginURL] = remoteWasm2
	reg.files[pluginURL+".sig"] = remoteSig2

	// CheckForUpdates should reload d2r (local changed) and rimworld (remote updated).
	updated, err := mgr.CheckForUpdates(context.Background())
	if err != nil {
		t.Fatalf("CheckForUpdates: %v", err)
	}

	got := map[string]bool{}
	for _, g := range updated {
		got[g.GameID] = true
	}
	if !got["d2r"] {
		t.Error("d2r should be in updated list (local changed)")
	}
	if !got["rimworld"] {
		t.Error("rimworld should be in updated list (remote updated)")
	}
}

// -- Cache-hit verification (finding 1.1 / epic R4) ---------------------------

func TestEnsurePlugin_CacheHit_TamperedRejected(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("cached wasm")
	sig, hash := signAndHash(t, priv, wasm)

	cache := NewCache(t.TempDir())
	// Cache holds a signature that does NOT match the (tampered) bytes.
	tampered := append([]byte(nil), wasm...)
	tampered[0] ^= 0xFF
	if err := cache.Write("d2r", "1.0.0", tampered, sig); err != nil {
		t.Fatalf("cache write: %v", err)
	}

	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			"d2r": {GameID: "d2r", Version: "1.0.0", SHA256: hash, URL: pluginURL},
		},
		// With no valid download available, EnsurePlugin errors and the loader
		// never sees the poisoned cached bytes.
	}
	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())

	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err == nil {
		t.Fatal("expected error for tampered cached plugin")
	}
	loader.mu.Lock()
	n := len(loader.loaded)
	loader.mu.Unlock()
	if n != 0 {
		t.Errorf("loader invoked %d times for a poisoned cache; want 0", n)
	}
}

func TestEnsurePlugin_CacheHit_SHA256Mismatch(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("cached wasm")
	sig, _ := signAndHash(t, priv, wasm)

	cache := NewCache(t.TempDir())
	if err := cache.Write("d2r", "1.0.0", wasm, sig); err != nil {
		t.Fatalf("cache write: %v", err)
	}

	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			// Signature is valid, but the manifest SHA256 disagrees: the
			// cache-hit path must reject it. With no valid download available,
			// EnsurePlugin errors and the loader never sees the cached bytes.
			"d2r": {GameID: "d2r", Version: "1.0.0", SHA256: "deadbeef", URL: pluginURL},
		},
	}
	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())

	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err == nil {
		t.Fatal("expected sha256-mismatch error on cache-hit path")
	}
	if !cache.HasVersion("d2r", "1.0.0") {
		t.Fatal("failed repair removed the existing cache")
	}
	loader.mu.Lock()
	n := len(loader.loaded)
	loader.mu.Unlock()
	if n != 0 {
		t.Errorf("loader invoked %d times despite sha256 mismatch; want 0", n)
	}
}

func TestEnsurePlugin_MissingFromManifest_LoadsVerifiedCache(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("cached d2r wasm")
	sig, hash := signAndHash(t, priv, wasm)
	cache := NewCache(t.TempDir())
	v1 := &fakeRegistry{key: priv, manifest: map[string]PluginInfo{"d2r": {
		Version: "1.0.0", SHA256: hash, URL: pluginURL, Unit: "directory", Members: []string{"world.sav"},
	}}, files: map[string][]byte{pluginURL: wasm, pluginURL + ".sig": sig}}
	if err := NewManager(v1, cache, &fakeLoader{}, pub, testLogger()).EnsurePlugin(t.Context(), "d2r"); err != nil {
		t.Fatal(err)
	}
	loader := &fakeLoader{}
	ring := localapi.NewDaemonRingBuffer(5, slog.NewJSONHandler(&bytes.Buffer{}, nil), "2.0.0")
	mgr := NewManager(&fakeRegistry{}, cache, loader, pub, slog.New(ring))

	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err != nil {
		t.Fatalf("EnsurePlugin: %v", err)
	}
	if got := loader.loadedBytes["d2r"]; len(got) != 1 || !bytes.Equal(got[0], wasm) {
		t.Fatalf("loaded bytes = %q, want exactly %q", got, wasm)
	}
	view, err := mgr.Manifests(t.Context())
	if err != nil || view["d2r"].Unit != "directory" || !slices.Equal(view["d2r"].Members, []string{"world.sav"}) {
		t.Fatalf("missing cached input contract: %v %v", view, err)
	}
	preview := localapi.FormatDiagnostics(ring.Entries())
	if !strings.Contains(preview, "missing from manifest") || !strings.Contains(preview, "component=plugins") ||
		strings.Contains(preview, "d2r") || strings.Contains(preview, "1.0.0") {
		t.Fatalf("logs = %q, want missing-from-manifest warning", preview)
	}
}

func TestEnsurePlugin_MissingFromManifest_NoCache_UnknownPlugin(t *testing.T) {
	pub, _ := generateTestKeys(t)
	loader := &fakeLoader{}
	mgr := NewManager(
		&fakeRegistry{manifest: map[string]PluginInfo{}},
		NewCache(t.TempDir()), loader, pub, testLogger(),
	)

	err := mgr.EnsurePlugin(context.Background(), "d2r")
	if err == nil || !strings.Contains(err.Error(), "unknown plugin: d2r") {
		t.Fatalf("EnsurePlugin error = %v, want unknown plugin", err)
	}
	if len(loader.loaded) != 0 {
		t.Fatalf("loader invoked %d times, want 0", len(loader.loaded))
	}
}

func TestEnsurePlugin_MissingFromManifest_UnsafeGameID_NoCacheAccess(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("escaped cached wasm")
	sig, _ := signAndHash(t, priv, wasm)
	root := t.TempDir()
	cache := NewCache(filepath.Join(root, "cache"))
	if err := cache.Write("../escape", "1.0.0", wasm, sig); err != nil {
		t.Fatalf("write escaped cache fixture: %v", err)
	}
	loader := &fakeLoader{}
	mgr := NewManager(
		&fakeRegistry{manifest: map[string]PluginInfo{}},
		cache, loader, pub, testLogger(),
	)

	err := mgr.EnsurePlugin(context.Background(), "../escape")
	if err == nil || !strings.Contains(err.Error(), "unknown plugin: ../escape") {
		t.Fatalf("EnsurePlugin error = %v, want unknown plugin", err)
	}
	if len(loader.loaded) != 0 {
		t.Fatalf("loader invoked %d times, want 0", len(loader.loaded))
	}
}

func TestEnsurePlugin_MissingFromManifest_CacheReadErrorWarns(t *testing.T) {
	pub, _ := generateTestKeys(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "d2r", "parser.wasm"), 0o750); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	mgr := NewManager(
		&fakeRegistry{manifest: map[string]PluginInfo{}},
		NewCache(dir), &fakeLoader{}, pub, warningLogger(&logs),
	)

	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err == nil {
		t.Fatal("EnsurePlugin = nil, want unknown plugin error")
	}
	if !strings.Contains(logs.String(), "failed to read cached plugin") {
		t.Fatalf("logs = %q, want cache read warning", logs.String())
	}
}

func TestEnsurePlugin_MissingFromManifest_CorruptCache_Fails(t *testing.T) {
	for _, tc := range []struct {
		name    string
		corrupt func(t *testing.T, dir string)
	}{
		{"signature", func(t *testing.T, dir string) {
			t.Helper()
			path := filepath.Join(dir, "d2r", "parser.wasm.sig")
			if err := os.WriteFile(path, make([]byte, ed25519.SignatureSize), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"hash", func(t *testing.T, dir string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(dir, "d2r", "sha256.txt"), []byte("deadbeef\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pub, priv := generateTestKeys(t)
			wasm := []byte("cached wasm")
			sig, _ := signAndHash(t, priv, wasm)
			dir := t.TempDir()
			cache := NewCache(dir)
			writeFlatCache(t, dir, "d2r", "1.0.0", wasm, sig)
			tc.corrupt(t, dir)
			loader := &fakeLoader{}
			var logs bytes.Buffer
			mgr := NewManager(
				&fakeRegistry{manifest: map[string]PluginInfo{}},
				cache,
				loader,
				pub,
				warningLogger(&logs),
			)
			if err := mgr.EnsurePlugin(context.Background(), "d2r"); err == nil {
				t.Fatal("EnsurePlugin = nil, want error")
			}
			// Flat caches would also fail later because they lack an input contract.
			if !strings.Contains(logs.String(), "cached verification failed") {
				t.Fatalf("expected verification failure, got %s", &logs)
			}
			if len(loader.loaded) != 0 {
				t.Fatalf("loader invoked %d times, want 0", len(loader.loaded))
			}
		})
	}
}

func TestEnsurePlugin_MinDaemonVersionGuard_FailsSafeEvenWithCache(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("cached palworld wasm")
	sig, _ := signAndHash(t, priv, wasm)
	cache := NewCache(t.TempDir())
	if err := cache.Write("palworld", "1.0.0", wasm, sig); err != nil {
		t.Fatal(err)
	}
	loader := &fakeLoader{}
	mgr := NewManager(
		&fakeRegistry{manifest: twoGamesManifest("2.0.0")},
		cache, loader, pub, testLogger(), WithDaemonVersion("1.5.0"),
	)
	if err := mgr.EnsurePlugin(context.Background(), "palworld"); err == nil {
		t.Fatal("EnsurePlugin = nil, want gated error")
	}
	if len(loader.loaded) != 0 {
		t.Fatalf("loader invoked %d times, want 0", len(loader.loaded))
	}
}

func TestEnsurePlugin_CacheHit_SHA256Mismatch_RedownloadsFreshBytes(t *testing.T) {
	testCacheHitRedownloadsFreshBytes(t, false)
}

func TestEnsurePlugin_CacheHit_BadSignature_RedownloadsFreshBytes(t *testing.T) {
	testCacheHitRedownloadsFreshBytes(t, true)
}

func testCacheHitRedownloadsFreshBytes(t *testing.T, corruptSignature bool) {
	t.Helper()
	pub, priv := generateTestKeys(t)
	cachedWasm := []byte("old wasm")
	cachedSig, _ := signAndHash(t, priv, cachedWasm)
	newWasm := []byte("new wasm")
	newSig, newHash := signAndHash(t, priv, newWasm)
	if corruptSignature {
		// Only the signature is stale. The bytes and cached digest are current.
		cachedWasm = newWasm
	}
	cache := NewCache(t.TempDir())
	if err := cache.Write("d2r", "1.0.0", cachedWasm, cachedSig); err != nil {
		t.Fatal(err)
	}
	stalePath := filepath.Join(cache.dir, "d2r", "stale.txt")
	if err := os.WriteFile(stalePath, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := &countingRegistry{fakeRegistry: fakeRegistry{
		manifest: map[string]PluginInfo{"d2r": {GameID: "d2r", Version: "1.0.0", SHA256: newHash, URL: pluginURL}},
		files:    map[string][]byte{pluginURL: newWasm, pluginURL + ".sig": newSig},
	}}
	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err != nil {
		t.Fatalf("EnsurePlugin: %v", err)
	}
	if got := loader.loadedBytes["d2r"]; len(got) != 1 || !bytes.Equal(got[0], newWasm) {
		t.Fatalf("loaded bytes = %q, want exactly fresh %q", got, newWasm)
	}
	repaired, err := cache.read("d2r")
	if err != nil || reg.downloadCount != 2 || repaired.SHA256 != newHash ||
		!bytes.Equal(repaired.wasm, newWasm) || !bytes.Equal(repaired.Signature, newSig) {
		t.Fatalf(
			"expected a fresh parser and signature, downloads=%d cache=%+v err=%v",
			reg.downloadCount,
			repaired,
			err,
		)
	}
	if data, err := os.ReadFile(stalePath); err != nil || string(data) != "stale" {
		t.Fatalf("unrelated file changed: %v", err)
	}
}

func TestEnsurePlugin_CacheHit_LoaderError_NoEvictNoRedownload(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("cached wasm")
	sig, hash := signAndHash(t, priv, wasm)
	dir := t.TempDir()
	cache := NewCache(dir)
	if err := cache.Write("d2r", "1.0.0", wasm, sig); err != nil {
		t.Fatal(err)
	}
	reg := &countingRegistry{fakeRegistry: fakeRegistry{manifest: map[string]PluginInfo{
		"d2r": {GameID: "d2r", Version: "1.0.0", SHA256: hash, URL: pluginURL},
	}}}
	loadErr := fmt.Errorf("runtime rejected plugin")
	loader := &fakeLoader{loadErr: map[string]error{"d2r": loadErr}}
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	err := mgr.EnsurePlugin(context.Background(), "d2r")
	if err == nil || !strings.Contains(err.Error(), loadErr.Error()) {
		t.Fatalf("EnsurePlugin error = %v, want %v", err, loadErr)
	}
	if reg.downloadCount != 0 {
		t.Fatalf("downloads = %d, want 0", reg.downloadCount)
	}
	gotWasm, gotSig, gotVersion, err := cache.Read("d2r")
	if err != nil {
		t.Fatalf("read cache after loader error: %v", err)
	}
	if !bytes.Equal(gotWasm, wasm) {
		t.Fatalf("cached wasm = %q, want %q", gotWasm, wasm)
	}
	if !bytes.Equal(gotSig, sig) {
		t.Fatalf("cached signature = %q, want %q", gotSig, sig)
	}
	if gotVersion != "1.0.0" {
		t.Fatalf("cached version = %q, want %q", gotVersion, "1.0.0")
	}
	if gotHash := cache.SHA256("d2r"); gotHash != hash {
		t.Fatalf("cached SHA256 = %q, want %q", gotHash, hash)
	}
	if _, err := os.Stat(filepath.Join(dir, "d2r")); err != nil {
		t.Fatalf("cache evicted after loader error: %v", err)
	}
}

func TestEnsurePlugin_UnsafeGameID_NoDownload(t *testing.T) {
	pub, priv := generateTestKeys(t)
	gameID := "d2r/legacy"
	wasm := []byte("cached wasm")
	sig, _ := signAndHash(t, priv, wasm)
	cache := NewCache(t.TempDir())
	if err := cache.Write(gameID, "1.0.0", wasm, sig); err != nil {
		t.Fatal(err)
	}

	freshWasm := []byte("fresh wasm")
	freshSig, freshHash := signAndHash(t, priv, freshWasm)
	reg := &countingRegistry{fakeRegistry: fakeRegistry{
		manifest: map[string]PluginInfo{gameID: {
			GameID: gameID, Version: "1.0.0", SHA256: freshHash, URL: pluginURL,
		}},
		files: map[string][]byte{pluginURL: freshWasm, pluginURL + ".sig": freshSig},
	}}
	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())

	err := mgr.EnsurePlugin(context.Background(), gameID)
	if err == nil || !strings.Contains(err.Error(), "invalid game ID") {
		t.Fatalf("EnsurePlugin error = %v, want invalid game ID", err)
	}
	if reg.downloadCount != 0 {
		t.Fatalf("downloads = %d, want 0", reg.downloadCount)
	}
	if len(loader.loaded) != 0 {
		t.Fatalf("loader invoked %d times, want 0", len(loader.loaded))
	}
	gotWasm, gotSig, gotVersion, readErr := cache.Read(gameID)
	if readErr != nil {
		t.Fatalf("read cache after refused game ID: %v", readErr)
	}
	if !bytes.Equal(gotWasm, wasm) || !bytes.Equal(gotSig, sig) || gotVersion != "1.0.0" {
		t.Fatalf("cached files changed after refused game ID: wasm=%q sig=%q version=%q", gotWasm, gotSig, gotVersion)
	}
}

// -- Local plugin signature required (finding 1.2 / epic R5) ------------------

func TestEnsurePlugin_LocalOverride_MissingSigFatal(t *testing.T) {
	localDir := t.TempDir()
	gameDir := filepath.Join(localDir, "d2r")
	if err := os.MkdirAll(gameDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gameDir, "parser.wasm"), []byte("unsigned local"), 0o600); err != nil {
		t.Fatalf("write wasm: %v", err)
	}

	pub, _ := generateTestKeys(t)
	loader := &fakeLoader{}
	mgr := NewManager(nil, NewCache(t.TempDir()), loader, pub, testLogger())
	mgr.SetLocalDir(localDir)

	err := mgr.EnsurePlugin(context.Background(), "d2r")
	if err == nil {
		t.Fatal("expected fatal error for local plugin with no .sig")
	}
	if !strings.Contains(err.Error(), "signature") {
		t.Errorf("error = %v, want it to mention the missing signature", err)
	}
	loader.mu.Lock()
	n := len(loader.loaded)
	loader.mu.Unlock()
	if n != 0 {
		t.Errorf("loader invoked %d times for unsigned local plugin; want 0", n)
	}
}

// -- Plugin anti-rollback (epic R8 plugin half, lightweight a2) ---------------

func TestEnsurePlugin_RollbackRefused(t *testing.T) {
	pub, priv := generateTestKeys(t)
	// Cached v2 with its own bytes.
	cachedWasm := []byte("d2r v2 wasm")
	cachedSig := signing.Sign(priv, cachedWasm)
	cache := NewCache(t.TempDir())
	if err := cache.Write("d2r", "2.0.0", cachedWasm, cachedSig); err != nil {
		t.Fatalf("cache write: %v", err)
	}

	// Signed manifest offers an OLDER v1 with different bytes.
	oldWasm := []byte("d2r v1 wasm")
	oldSig, oldHash := signAndHash(t, priv, oldWasm)
	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			"d2r": {GameID: "d2r", Version: "1.0.0", SHA256: oldHash, URL: pluginURL},
		},
		files: map[string][]byte{pluginURL: oldWasm, pluginURL + ".sig": oldSig},
	}
	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())

	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err == nil {
		t.Fatal("expected anti-rollback refusal for an older manifest version")
	}
	loader.mu.Lock()
	n := len(loader.loaded)
	loader.mu.Unlock()
	if n != 0 {
		t.Errorf("loader invoked %d times on a rollback; want 0 (no downgrade load)", n)
	}
	// Cached v2 must remain.
	if !cache.HasVersion("d2r", "2.0.0") {
		t.Error("cached v2 was disturbed by the refused rollback")
	}
}

func TestEnsurePlugin_RollbackGarbageVersionRefused(t *testing.T) {
	pub, priv := generateTestKeys(t)
	cachedWasm := []byte("d2r v1 wasm")
	cache := NewCache(t.TempDir())
	if err := cache.Write("d2r", "1.0.0", cachedWasm, signing.Sign(priv, cachedWasm)); err != nil {
		t.Fatalf("cache write: %v", err)
	}

	garbageWasm := []byte("d2r garbage wasm")
	garbageSig, garbageHash := signAndHash(t, priv, garbageWasm)
	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			"d2r": {GameID: "d2r", Version: "not-a-version", SHA256: garbageHash, URL: pluginURL},
		},
		files: map[string][]byte{pluginURL: garbageWasm, pluginURL + ".sig": garbageSig},
	}
	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())

	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err == nil {
		t.Fatal("expected refusal: a non-numeric manifest version must compare as not-newer (fail closed)")
	}
}

func TestEnsurePlugin_UpgradeProceeds(t *testing.T) {
	pub, priv := generateTestKeys(t)
	cachedWasm := []byte("d2r v1 wasm")
	cache := NewCache(t.TempDir())
	if err := cache.Write("d2r", "1.0.0", cachedWasm, signing.Sign(priv, cachedWasm)); err != nil {
		t.Fatalf("cache write: %v", err)
	}

	newWasm := []byte("d2r v2 wasm")
	newSig, newHash := signAndHash(t, priv, newWasm)
	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			"d2r": {GameID: "d2r", Version: "2.0.0", SHA256: newHash, URL: pluginURL},
		},
		files: map[string][]byte{pluginURL: newWasm, pluginURL + ".sig": newSig},
	}
	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())

	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err != nil {
		t.Fatalf("upgrade should proceed: %v", err)
	}
	if !cache.HasVersion("d2r", "2.0.0") {
		t.Error("expected cache updated to v2 after upgrade")
	}
}

func TestEnsurePlugin_FirstInstallProceeds(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("d2r wasm")
	sig, hash := signAndHash(t, priv, wasm)
	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			"d2r": {GameID: "d2r", Version: "1.0.0", SHA256: hash, URL: pluginURL},
		},
		files: map[string][]byte{pluginURL: wasm, pluginURL + ".sig": sig},
	}
	loader := &fakeLoader{}
	mgr := NewManager(reg, NewCache(t.TempDir()), loader, pub, testLogger())

	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err != nil {
		t.Fatalf("first install (no cache anchor) should proceed: %v", err)
	}
}

// --- min_daemon_version guard ---

func twoGamesManifest(newerMinVersion string) map[string]PluginInfo {
	return map[string]PluginInfo{
		"d2r": {
			GameID: "d2r", Version: "1.0.0", SHA256: "abc", URL: pluginURL,
			DefaultPaths: map[string]string{"linux": "~/Games/d2r"},
		},
		"palworld": {
			GameID: "palworld", Version: "1.0.0", SHA256: "def",
			URL:              "https://example.com/plugins/palworld/parser.wasm",
			DefaultPaths:     map[string]string{"linux": "~/palworld/SaveGames/*/*"},
			Unit:             "directory",
			MinDaemonVersion: newerMinVersion,
		},
	}
}

// TestManifests_MinDaemonVersionGuard_SkipsTooNewPlugin proves a manifest
// entry requiring a daemon version newer than this one is dropped from
// Manifests() with the other plugin unaffected.
func TestManifests_MinDaemonVersionGuard_SkipsTooNewPlugin(t *testing.T) {
	reg := &fakeRegistry{manifest: twoGamesManifest("2.0.0")}
	mgr := NewManager(
		reg, NewCache(t.TempDir()), &fakeLoader{}, nil, testLogger(),
		WithDaemonVersion("1.5.0"),
	)

	got, err := mgr.Manifests(context.Background())
	if err != nil {
		t.Fatalf("Manifests: %v", err)
	}
	if _, ok := got["palworld"]; ok {
		t.Error("palworld should have been skipped: min_daemon_version 2.0.0 > daemon 1.5.0")
	}
	if _, ok := got["d2r"]; !ok {
		t.Error("d2r should be unaffected by the palworld guard")
	}
	if len(got) != 1 {
		t.Errorf("Manifests() = %d entries, want exactly 1 (d2r only): %v", len(got), got)
	}
}

// TestManifests_MinDaemonVersionGuard_EqualVersionPasses confirms the guard
// compares strictly-newer, not newer-or-equal: a plugin requiring exactly
// the running daemon version is not skipped.
func TestManifests_MinDaemonVersionGuard_EqualVersionPasses(t *testing.T) {
	reg := &fakeRegistry{manifest: twoGamesManifest("1.5.0")}
	mgr := NewManager(
		reg, NewCache(t.TempDir()), &fakeLoader{}, nil, testLogger(),
		WithDaemonVersion("1.5.0"),
	)

	got, err := mgr.Manifests(context.Background())
	if err != nil {
		t.Fatalf("Manifests: %v", err)
	}
	if _, ok := got["palworld"]; !ok {
		t.Error("palworld should pass: min_daemon_version 1.5.0 == daemon 1.5.0, not newer")
	}
}

// TestManifests_MinDaemonVersionGuard_NoOpWhenDaemonVersionUnset confirms
// the guard is inert when the daemon version was never configured (the
// default): filtering out entries without a known version to compare
// against would be worse than not filtering at all.
func TestManifests_MinDaemonVersionGuard_NoOpWhenDaemonVersionUnset(t *testing.T) {
	reg := &fakeRegistry{manifest: twoGamesManifest("999.0.0")}
	mgr := NewManager(reg, NewCache(t.TempDir()), &fakeLoader{}, nil, testLogger())

	got, err := mgr.Manifests(context.Background())
	if err != nil {
		t.Fatalf("Manifests: %v", err)
	}
	if len(got) != 2 {
		t.Errorf("Manifests() = %d entries, want 2 (guard inert without a configured daemon version)", len(got))
	}
}

// TestManifests_MinDaemonVersionGuard_NoOpForNonNumericDaemonVersion confirms
// the guard does not fail closed for an unstamped build: cmd/savecraftd
// defaults its version to "dev", and version.IsNewer parses any non-numeric
// segment as 0, which would otherwise make every non-empty
// min_daemon_version compare as newer than "dev" and drop every gated
// plugin.
func TestManifests_MinDaemonVersionGuard_NoOpForNonNumericDaemonVersion(t *testing.T) {
	reg := &fakeRegistry{manifest: twoGamesManifest("1.0.0")}
	mgr := NewManager(
		reg, NewCache(t.TempDir()), &fakeLoader{}, nil, testLogger(),
		WithDaemonVersion("dev"),
	)

	got, err := mgr.Manifests(context.Background())
	if err != nil {
		t.Fatalf("Manifests: %v", err)
	}
	if len(got) != 2 {
		t.Errorf(
			"Manifests() = %d entries, want 2 (guard must no-op for a non-numeric daemon version like \"dev\")",
			len(got),
		)
	}
}

// TestCheckForUpdates_MinDaemonVersionGuard_ExcludesGatedPlugin confirms the
// guard also applies to the remote-update check path, not just Manifests().
func TestCheckForUpdates_MinDaemonVersionGuard_ExcludesGatedPlugin(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("signed")
	sig, hash := signAndHash(t, priv, wasm)
	cache := NewCache(t.TempDir())
	reg := &fakeRegistry{manifest: twoGamesManifest("2.0.0"), files: map[string][]byte{}}
	for id, info := range reg.manifest {
		if err := cache.Write(id, "0.5", []byte("old"), nil); err != nil {
			t.Fatal(err)
		}
		info.SHA256 = hash
		reg.manifest[id] = info
		reg.files[info.URL], reg.files[info.URL+".sig"] = wasm, sig
	}
	mgr := NewManager(reg, cache, &fakeLoader{}, pub, testLogger(), WithDaemonVersion("1.5.0"))
	updated, err := mgr.CheckForUpdates(t.Context())
	if err != nil || len(updated) != 1 || updated[0].GameID != "d2r" || !cache.HasVersion("palworld", "0.5") {
		t.Fatalf("gated update: %v, %v", updated, err)
	}
}

// TestEnsurePlugin_MinDaemonVersionGuard_FailsSafeForGatedPlugin confirms
// that if EnsurePlugin is ever called for a version-gated game (which
// discovery should never surface), it fails with an error rather than
// loading a plugin whose contract this daemon doesn't understand yet — and
// that failure does not affect any other plugin.
func TestEnsurePlugin_MinDaemonVersionGuard_FailsSafeForGatedPlugin(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("d2r wasm")
	sig, hash := signAndHash(t, priv, wasm)
	manifest := twoGamesManifest("2.0.0")
	d2r := manifest["d2r"]
	d2r.SHA256 = hash
	manifest["d2r"] = d2r
	reg := &fakeRegistry{
		manifest: manifest,
		files:    map[string][]byte{pluginURL: wasm, pluginURL + ".sig": sig},
	}
	loader := &fakeLoader{}
	mgr := NewManager(
		reg, NewCache(t.TempDir()), loader, pub, testLogger(),
		WithDaemonVersion("1.5.0"),
	)

	if err := mgr.EnsurePlugin(context.Background(), "palworld"); err == nil {
		t.Error("EnsurePlugin(palworld) should fail: gated by min_daemon_version")
	}
	if err := mgr.EnsurePlugin(context.Background(), "d2r"); err != nil {
		t.Errorf("EnsurePlugin(d2r) should be unaffected by the palworld guard: %v", err)
	}
}

func TestRetagRequiresVerifiedSuccessfulLoad(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("unchanged")
	sig, hash := signAndHash(t, priv, wasm)
	dir := t.TempDir()
	cache := NewCache(dir)
	reg := &countingRegistry{fakeRegistry: fakeRegistry{manifest: map[string]PluginInfo{
		"game": {Version: "2", SHA256: hash, URL: pluginURL},
	}}}
	loader := &fakeLoader{loadErr: map[string]error{"game": fmt.Errorf("transient failure")}}
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	check := func(wantVersion string, loads int) {
		t.Helper()
		changed, err := mgr.CheckForUpdates(t.Context())
		if (err != nil) != (wantVersion == "1") || len(changed) != 0 || !cache.HasVersion("game", wantVersion) ||
			reg.downloadCount != 0 || len(loader.loaded) != loads {
			t.Fatalf(
				"updates=%v err=%v downloads=%d loads=%v want version %s",
				changed,
				err,
				reg.downloadCount,
				loader.loaded,
				wantVersion,
			)
		}
	}
	writeFlatCache(t, dir, "game", "1", wasm, []byte("invalid signature"))
	changed, err := mgr.CheckForUpdates(t.Context())
	if err == nil || len(changed) != 0 || len(loader.loaded) != 0 || !cache.HasVersion("game", "1") ||
		reg.downloadCount != 1 {
		t.Fatal("invalid signature must force a fresh download and preserve the old version on failure")
	}
	reg.downloadCount = 0
	writeFlatCache(t, dir, "game", "1", wasm, sig)
	check("1", 1)
	loader.loadErr = nil
	check("2", 2)
	check("2", 2)
}

func TestRemoteUpdatesRespectUnchangedAndFailedOverrides(t *testing.T) {
	pub, priv := generateTestKeys(t)
	remote := []byte("remote")
	sig, hash := signAndHash(t, priv, remote)
	reg := &countingRegistry{fakeRegistry: fakeRegistry{
		manifest: map[string]PluginInfo{"game": {Version: "2", SHA256: hash, URL: pluginURL}},
		files:    map[string][]byte{pluginURL: remote, pluginURL + ".sig": sig},
	}}
	cache := NewCache(t.TempDir())
	if err := cache.Write("game", "1", []byte("old"), signing.Sign(priv, []byte("old"))); err != nil {
		t.Fatal(err)
	}
	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	local := t.TempDir()
	mgr.SetLocalDir(local)
	gameDir := filepath.Join(local, "game")
	writeSignedLocal(t, gameDir, priv, []byte("local"))
	if err := mgr.EnsurePlugin(t.Context(), "game"); err != nil {
		t.Fatal(err)
	}
	for _, broken := range []bool{false, true} {
		if broken {
			if err := os.WriteFile(
				filepath.Join(gameDir, "parser.wasm"),
				[]byte("unsigned change"),
				0o600,
			); err != nil {
				t.Fatal(err)
			}
		}
		if changed, err := mgr.CheckForUpdates(t.Context()); (err != nil) != broken || len(changed) != 0 {
			t.Fatalf("periodic check: %v, %v", changed, err)
		}
		if activated, err := mgr.ActivateAvailable(t.Context(), "game", "2"); err != nil || activated != "" {
			t.Fatalf("notification: %q, %v", activated, err)
		}
	}
	if len(loader.loaded) != 1 || reg.downloadCount != 0 || !cache.HasVersion("game", "1") {
		t.Fatal("remote update superseded local override")
	}
}

func TestEnsurePlugin_StagingFailureDoesNotLoad(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("new")
	sig, hash := signAndHash(t, priv, wasm)
	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{"game": {Version: "1", SHA256: hash, URL: pluginURL}},
		files:    map[string][]byte{pluginURL: wasm, pluginURL + ".sig": sig},
	}
	dir := t.TempDir()
	loader := &fakeLoader{}
	mgr := NewManager(blockStageRegistry{reg, dir}, NewCache(dir), loader, pub, testLogger())
	err := mgr.EnsurePlugin(t.Context(), "game")
	if err == nil || !strings.Contains(err.Error(), "stage plugin") || len(loader.loaded) != 0 {
		t.Fatalf("staging failure: err=%v, loads=%v", err, loader.loaded)
	}
}

func TestEnsurePlugin_RejectsCorruptGenerationOnFallback(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("signed")
	sig, hash := signAndHash(t, priv, wasm)
	for _, corrupt := range []generation{
		{Version: "1", SHA256: "wrong", Signature: sig, wasm: wasm},
		{Version: "1", SHA256: hash, Signature: signing.Sign(priv, []byte("other")), wasm: wasm},
	} {
		// Both fixtures must be loadable if verification is skipped.
		corrupt.Contract = &inputContract{Unit: "file"}
		cache := NewCache(t.TempDir())
		stage, err := cache.stage("game", corrupt)
		if err != nil {
			t.Fatal(err)
		}
		if err := stage.promote(); err != nil {
			t.Fatal(err)
		}
		loader := &fakeLoader{}
		mgr := NewManager(&fakeRegistry{manifest: map[string]PluginInfo{}}, cache, loader, pub, testLogger())
		if err := mgr.EnsurePlugin(t.Context(), "game"); err == nil || len(loader.loaded) != 0 {
			t.Errorf("invalid cached generation accepted: %+v", corrupt)
		}
	}
}

type diagnosticProbeError struct{ calls int }

func (p *diagnosticProbeError) Error() string {
	p.calls++
	return "/home/CANARY"
}

func TestCacheDiagnostics(t *testing.T) {
	ring := localapi.NewDaemonRingBuffer(5, slog.NewJSONHandler(&bytes.Buffer{}, nil), "2.0.0")
	mgr := NewManager(&fakeRegistry{}, NewCache(t.TempDir()), &fakeLoader{}, nil, slog.New(ring))
	probe := &diagnosticProbeError{}
	mgr.reportFailedCache(t.Context(), "d2r", probe)
	if probe.calls != 0 || !strings.Contains(localapi.FormatDiagnostics(ring.Entries()), "cached plugin failed") {
		t.Fatalf("formatted error %d times, entries %v", probe.calls, ring.Entries())
	}
}
