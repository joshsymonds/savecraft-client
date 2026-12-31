package pluginmgr

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/joshsymonds/savecraft-client/internal/appname"
)

// Cache manages local plugin storage on disk.
type Cache struct {
	dir string
}

// NewCache creates a Cache rooted at the given directory.
func NewCache(dir string) *Cache {
	return &Cache{dir: dir}
}

// A generation is a single file: one JSON header line followed by raw WASM.
// The only publication step is a rename in the same directory. In particular,
// neither partially written files nor abandoned stages are read on restart.
const generationFile = "parser.cache"

type generation struct {
	Version   string `json:"version"`
	SHA256    string `json:"sha256"`
	Signature []byte `json:"signature"`
	wasm      []byte
}

func (c *Cache) read(gameID string) (generation, error) {
	dir := filepath.Join(c.dir, gameID)
	data, err := os.ReadFile(filepath.Clean(filepath.Join(dir, generationFile)))
	if os.IsNotExist(err) {
		return readFlatCache(dir)
	}
	if err != nil {
		return generation{}, fmt.Errorf("read cached generation: %w", err)
	}
	header, wasm, ok := bytes.Cut(data, []byte{'\n'})
	if !ok {
		return generation{}, fmt.Errorf("missing cache header")
	}
	var cached generation
	if decodeErr := json.Unmarshal(header, &cached); decodeErr != nil {
		return generation{}, fmt.Errorf("read cache header: %w", decodeErr)
	}
	cached.wasm = wasm
	return cached, nil
}

// Flat caches remain readable until the first successful replacement.
func readFlatCache(dir string) (generation, error) {
	wasm, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "parser.wasm")))
	if err != nil {
		return generation{}, fmt.Errorf("read cached wasm: %w", err)
	}
	sig, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "parser.wasm.sig")))
	if err != nil {
		return generation{}, fmt.Errorf("read cached sig: %w", err)
	}
	version, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "version.txt")))
	if err != nil {
		return generation{}, fmt.Errorf("read cached version: %w", err)
	}
	// Older caches may lack a digest. They still need a signed manifest
	// hash to load and cannot be used as a manifest fallback.
	hash, hashErr := os.ReadFile(filepath.Clean(filepath.Join(dir, "sha256.txt")))
	if hashErr != nil {
		hash = nil
	}
	return generation{strings.TrimSpace(string(version)), strings.TrimSpace(string(hash)), sig, wasm}, nil
}

// HasVersion returns true if the cached plugin matches the given version.
func (c *Cache) HasVersion(gameID, version string) bool {
	cached, err := c.read(gameID)
	return err == nil && cached.Version == version
}

// Read returns the cached wasm, sig, and version for a game.
func (c *Cache) Read(gameID string) (wasm, sig []byte, version string, err error) {
	cached, err := c.read(gameID)
	return cached.wasm, cached.Signature, cached.Version, err
}

// SHA256 returns the cached SHA256 hash for a game, or "" if unavailable.
func (c *Cache) SHA256(gameID string) string {
	cached, err := c.read(gameID)
	if err != nil {
		return ""
	}
	return cached.SHA256
}

type stagedGeneration struct {
	path   string
	target string
}

func (s stagedGeneration) discard() {
	if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
		slog.Default().Warn("failed to remove staged plugin", slog.Any("error", err))
	}
}

func (s stagedGeneration) promote() error {
	if err := os.Rename(s.path, s.target); err != nil {
		return fmt.Errorf("promote cached plugin: %w", err)
	}
	return nil
}

func (c *Cache) stage(gameID string, cached generation) (stagedGeneration, error) {
	dir := filepath.Join(c.dir, gameID)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return stagedGeneration{}, fmt.Errorf("create cache dir: %w", err)
	}
	file, err := os.CreateTemp(dir, ".parser-*")
	if err != nil {
		return stagedGeneration{}, fmt.Errorf("stage plugin: %w", err)
	}
	stage := stagedGeneration{file.Name(), filepath.Join(dir, generationFile)}
	if err = json.NewEncoder(file).Encode(cached); err == nil {
		_, err = file.Write(cached.wasm)
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		stage.discard()
		return stagedGeneration{}, fmt.Errorf("write staged plugin: %w", err)
	}
	return stage, nil
}

// Write stores a complete generation atomically.
func (c *Cache) Write(gameID, version string, wasm, sig []byte) error {
	hash := fmt.Sprintf("%x", sha256.Sum256(wasm))
	stage, err := c.stage(gameID, generation{version, hash, sig, wasm})
	if err != nil {
		return err
	}
	defer stage.discard()
	return stage.promote()
}

// Evict removes all cached files for a game.
func (c *Cache) Evict(gameID string) error {
	if err := validateGameID(gameID); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(c.dir, gameID)); err != nil {
		return fmt.Errorf("evict cached plugin %s: %w", gameID, err)
	}
	return nil
}

func validateGameID(gameID string) error {
	if gameID == "" || gameID == "." || gameID == ".." || strings.ContainsAny(gameID, `/\`) {
		return fmt.Errorf("invalid game ID %q", gameID)
	}
	return nil
}

// UpdateVersion re-tags the cached binary as one complete generation.
func (c *Cache) UpdateVersion(gameID, version, sha256Hash string) error {
	cached, err := c.read(gameID)
	if err != nil {
		return err
	}
	if fmt.Sprintf("%x", sha256.Sum256(cached.wasm)) != sha256Hash {
		return fmt.Errorf("cached plugin hash mismatch")
	}
	return c.Write(gameID, version, cached.wasm, cached.Signature)
}

// DefaultCacheDir returns the platform-appropriate cache directory for plugins.
// The appName determines the directory name (e.cached. "savecraft" or "savecraft-staging").
func DefaultCacheDir(appName string) string {
	if env := os.Getenv("SAVECRAFT_CACHE_DIR"); env != "" {
		return env
	}

	switch runtime.GOOS {
	case "darwin":
		return darwinCacheDir(appName)
	case "windows":
		return windowsCacheDir(appName)
	default:
		return linuxCacheDir(appName)
	}
}

func darwinCacheDir(appName string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".", appName, "plugins")
	}
	return filepath.Join(
		home, "Library", "Application Support", appname.TitleName(appName), "plugins",
	)
}

func windowsCacheDir(appName string) string {
	if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
		return filepath.Join(localAppData, appname.TitleName(appName), "plugins")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".", appName, "plugins")
	}
	return filepath.Join(
		home, "AppData", "Local", appname.TitleName(appName), "plugins",
	)
}

func linuxCacheDir(appName string) string {
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, appName, "plugins")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".", appName, "plugins")
	}
	return filepath.Join(
		home, ".local", "share", appName, "plugins",
	)
}
