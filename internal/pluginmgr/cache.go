package pluginmgr

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	Version   string          `json:"version"`
	SHA256    string          `json:"sha256"`
	Signature []byte          `json:"signature"`
	Contract  *inputContract  `json:"contract,omitempty"`
	Manifest  *signedManifest `json:"manifest,omitempty"`
	wasm      []byte
}

// Only save the input selection contract. Never take a URL or discovery
// path from the disk cache.
type inputContract struct {
	Unit        string   `json:"unit,omitempty"`
	Members     []string `json:"members,omitempty"`
	ExcludeDirs []string `json:"exclude_dirs,omitempty"` //nolint:tagliatelle // Existing cache headers use exclude_dirs.
}

// Locate the terminator before decoding. In particular, a sparse file
// with no header must not become a file-sized allocation. A long input
// contract can span buffers, so buffer size is not a format limit.
func cacheHeader(file *os.File, size int64) (generation, int64, error) {
	reader := bufio.NewReader(io.NewSectionReader(file, 0, size))
	var offset int64
	for {
		part, err := reader.ReadSlice('\n')
		offset += int64(len(part))
		if bytes.IndexByte(part, 0) >= 0 || err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return generation{}, 0, errors.New("read cache header: missing or malformed record")
		}
		if err == nil {
			break
		}
	}
	var cached generation
	decoder := json.NewDecoder(io.NewSectionReader(file, 0, offset))
	if err := decoder.Decode(&cached); err != nil || decoder.Decode(new(any)) != io.EOF {
		return generation{}, 0, errors.New("read cache header: invalid metadata")
	}
	return cached, offset, nil
}

// A stable payload with a mismatched digest can be replaced. Keep the
// header version for the installer's rollback check, without exposing bytes.
type corruptPayloadError struct {
	version string
}

func (e *corruptPayloadError) Error() string { return "cached wasm incomplete or corrupt" }

// Read only a validated extent. The digest check is a corruption check,
// not authorization. The manager still verifies the manifest and signature.
// A valid module requires its bytes in memory for verification and loading.
func cachePayload(file *os.File, offset, size int64, header *generation) ([]byte, error) {
	if len(header.SHA256) != sha256.Size*2 {
		return nil, errors.New("invalid cached wasm digest")
	}
	body := io.NewSectionReader(file, offset, size-offset)
	digest := sha256.New()
	if n, err := io.Copy(digest, body); err != nil || n != size-offset {
		return nil, errors.New("failed to read complete cached wasm")
	}
	if info, err := file.Stat(); err != nil || info.Size() != size {
		return nil, errors.New("cache changed during verification")
	}
	if fmt.Sprintf("%x", digest.Sum(nil)) != header.SHA256 {
		return nil, &corruptPayloadError{version: header.Version}
	}
	data := make([]byte, size-offset)
	if _, err := file.ReadAt(data, offset); err != nil {
		return nil, fmt.Errorf("read cached wasm: %w", err)
	}
	if info, err := file.Stat(); err != nil || info.Size() != size {
		return nil, errors.New("cache changed during read")
	}
	return data, nil
}

// version reads only metadata for idle checks, even for a large WASM payload.
func (c *Cache) version(gameID string) (string, error) {
	cached, err := c.readGeneration(gameID, false)
	return cached.Version, err
}

func (c *Cache) read(gameID string) (generation, error) {
	return c.readGeneration(gameID, true)
}

func (c *Cache) readGeneration(gameID string, payload bool) (generation, error) {
	dir := filepath.Join(c.dir, gameID)
	file, err := os.Open(filepath.Clean(filepath.Join(dir, generationFile)))
	if os.IsNotExist(err) {
		if payload {
			return readFlatCache(dir)
		}
		data, readErr := os.ReadFile(filepath.Clean(filepath.Join(dir, "version.txt")))
		if readErr != nil {
			return generation{}, fmt.Errorf("read cached version: %w", readErr)
		}
		return generation{Version: strings.TrimSpace(string(data))}, nil
	}
	if err != nil {
		return generation{}, fmt.Errorf("open cached generation: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return generation{}, errors.New("invalid cached generation")
	}
	cached, offset, err := cacheHeader(file, info.Size())
	if err != nil || !payload {
		return cached, err
	}
	cached.wasm, err = cachePayload(file, offset, info.Size(), &cached)
	if err != nil {
		return generation{}, err
	}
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
	return generation{
		Version:   strings.TrimSpace(string(version)),
		SHA256:    strings.TrimSpace(string(hash)),
		Signature: sig,
		wasm:      wasm,
	}, nil
}

// HasVersion returns true if the cached plugin matches the given version.
func (c *Cache) HasVersion(gameID, version string) bool {
	cached, err := c.version(gameID)
	return err == nil && cached == version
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
	path       string
	target     string
	createdDir bool
}

func (s stagedGeneration) discard() {
	if s.createdDir {
		// Only remove our own directory if still empty after a failed first install.
		defer removeEmptyCacheDir(filepath.Dir(s.target))
	}
	if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
		slog.Default().Warn("failed to remove staged plugin", slog.Any("error", err))
	}
}

func removeEmptyCacheDir(dir string) {
	// A promoted generation or unrelated files can keep the directory nonempty.
	if err := os.Remove(dir); err != nil && !os.IsNotExist(err) && !os.IsExist(err) {
		slog.Default().Warn("failed to remove plugin cache directory", slog.Any("error", err))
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
	if err := os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
		return stagedGeneration{}, fmt.Errorf("create cache dir: %w", err)
	}
	err := os.Mkdir(dir, 0o750)
	if err != nil && !os.IsExist(err) {
		return stagedGeneration{}, fmt.Errorf("create cache dir: %w", err)
	}
	stage := stagedGeneration{target: filepath.Join(dir, generationFile), createdDir: err == nil}
	file, err := os.CreateTemp(dir, ".parser-*")
	if err != nil {
		if stage.createdDir {
			removeEmptyCacheDir(dir)
		}
		return stagedGeneration{}, fmt.Errorf("stage plugin: %w", err)
	}
	stage.path = file.Name()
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
	stage, err := c.stage(gameID, generation{Version: version, SHA256: hash, Signature: sig, wasm: wasm})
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
	dir := filepath.Join(c.dir, gameID)
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !info.IsDir() {
		return fmt.Errorf("invalid cache directory for %s", gameID)
	}
	for _, name := range []string{generationFile, "parser.wasm", "parser.wasm.sig", "version.txt", "sha256.txt"} {
		if removeErr := os.Remove(filepath.Join(dir, name)); removeErr != nil && !os.IsNotExist(removeErr) {
			return fmt.Errorf("evict cached plugin %s: %w", gameID, removeErr)
		}
	}
	// The directory may contain unrelated files. Never remove it recursively.
	removeEmptyCacheDir(dir)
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
	cached.Version, cached.SHA256 = version, sha256Hash
	stage, err := c.stage(gameID, cached)
	if err != nil {
		return err
	}
	defer stage.discard()
	return stage.promote()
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
	if xdg := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(xdg) {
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

// CheckCacheContents prevents granting service writes to an unrelated tree.
// Accept a new cache or the layout written by Cache.Write and the updater.
func CheckCacheContents(dir string) error {
	return CheckServiceCache(dir, "")
}

// CheckServiceCache also recognizes an empty game directory left before
// stage creation in the application's own default plugin directory. On
// arbitrary overrides an empty subdirectory is not evidence of ownership.
func CheckServiceCache(dir, defaultDir string) error {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect plugin cache: %w", err)
	}
	for _, entry := range entries {
		child := filepath.Join(dir, entry.Name())
		if !entry.IsDir() || !isCacheDirectory(child, entry.Name() == "updates", dir == defaultDir) {
			return fmt.Errorf("SAVECRAFT_CACHE_DIR must be dedicated to plugins: %s", dir)
		}
	}
	return nil
}

// A migration may leave a flat parser alongside a published generation.
// Validate the whole directory before granting service writes. Signature
// and digest verification still happen on load.
func isCacheDirectory(dir string, updates, allowEmpty bool) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	var found, stage, metadata bool
	for _, entry := range entries {
		info, statErr := entry.Info()
		if statErr != nil || !info.Mode().IsRegular() {
			return false
		}
		if updates {
			switch entry.Name() {
			case "daemon-update.tmp", "daemon-update.tmp.sig", "tray-release.json", "tray-release.json.tmp":
				continue
			default:
				return false
			}
		}
		switch entry.Name() {
		case generationFile, "parser.wasm":
			found = true
		case "parser.wasm.sig", "sha256.txt", "version.txt":
			metadata = true
		default:
			if !isParserStage(entry.Name()) {
				return false
			}
			stage = true
		}
	}
	return updates || found || (!metadata && (stage || allowEmpty))
}

// os.CreateTemp uses a decimal suffix. A failed first load may leave
// only the stage, with no published generation.
func isParserStage(name string) bool {
	suffix, ok := strings.CutPrefix(name, ".parser-")
	return ok && suffix != "" && strings.Trim(suffix, "0123456789") == ""
}
