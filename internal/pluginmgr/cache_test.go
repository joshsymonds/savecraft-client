package pluginmgr

import (
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCache_WriteAndRead(t *testing.T) {
	dir := t.TempDir()
	cache := NewCache(dir)

	wasm := []byte("wasm data")
	sig := []byte("sig data")

	if err := cache.Write("d2r", "1.0.0", wasm, sig); err != nil {
		t.Fatalf("Write: %v", err)
	}

	gotWasm, gotSig, gotVer, err := cache.Read("d2r")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if string(gotWasm) != "wasm data" {
		t.Errorf("wasm = %q, want %q", gotWasm, "wasm data")
	}
	if string(gotSig) != "sig data" {
		t.Errorf("sig = %q, want %q", gotSig, "sig data")
	}
	if gotVer != "1.0.0" {
		t.Errorf("version = %q, want 1.0.0", gotVer)
	}
}

func TestCache_HasVersion(t *testing.T) {
	dir := t.TempDir()
	cache := NewCache(dir)

	// Not cached yet.
	if cache.HasVersion("d2r", "1.0.0") {
		t.Error("HasVersion should return false for missing game")
	}

	if err := cache.Write("d2r", "1.0.0", []byte("w"), []byte("s")); err != nil {
		t.Fatalf("Write: %v", err)
	}

	if !cache.HasVersion("d2r", "1.0.0") {
		t.Error("HasVersion should return true for matching version")
	}
	if cache.HasVersion("d2r", "2.0.0") {
		t.Error("HasVersion should return false for different version")
	}
}

func TestCache_Read_MissingWasm(t *testing.T) {
	dir := t.TempDir()
	cache := NewCache(dir)

	_, _, _, err := cache.Read("d2r")
	if err == nil {
		t.Fatal("expected error reading missing cache")
	}
}

func TestCache_Read_MissingSig(t *testing.T) {
	dir := t.TempDir()
	cache := NewCache(dir)

	gameDir := filepath.Join(dir, "d2r")
	if err := os.MkdirAll(gameDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(gameDir, "parser.wasm"), []byte("w"), 0o600,
	); err != nil {
		t.Fatal(err)
	}

	_, _, _, err := cache.Read("d2r")
	if err == nil {
		t.Fatal("expected error when sig file missing")
	}
}

func TestCache_Read_MissingVersion(t *testing.T) {
	dir := t.TempDir()
	cache := NewCache(dir)

	gameDir := filepath.Join(dir, "d2r")
	if err := os.MkdirAll(gameDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(gameDir, "parser.wasm"), []byte("w"), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(gameDir, "parser.wasm.sig"), []byte("s"), 0o600,
	); err != nil {
		t.Fatal(err)
	}

	_, _, _, err := cache.Read("d2r")
	if err == nil {
		t.Fatal("expected error when version.txt missing")
	}
}

func TestCache_SHA256_AfterWrite(t *testing.T) {
	dir := t.TempDir()
	cache := NewCache(dir)

	wasm := []byte("wasm data")
	if err := cache.Write("d2r", "1.0.0", wasm, []byte("sig")); err != nil {
		t.Fatalf("Write: %v", err)
	}

	h := sha256.Sum256(wasm)
	want := fmt.Sprintf("%x", h)
	got := cache.SHA256("d2r")
	if got != want {
		t.Errorf("SHA256 = %q, want %q", got, want)
	}
}

func TestCache_SHA256_Missing(t *testing.T) {
	dir := t.TempDir()
	cache := NewCache(dir)

	got := cache.SHA256("nonexistent")
	if got != "" {
		t.Errorf("SHA256 = %q, want empty string for missing plugin", got)
	}
}

func TestCache_Evict_RemovesGameDir(t *testing.T) {
	dir := t.TempDir()
	cache := NewCache(dir)
	if err := cache.Write("d2r", "1.0.0", []byte("wasm"), []byte("sig")); err != nil {
		t.Fatalf("Write: %v", err)
	}

	if err := cache.Evict("d2r"); err != nil {
		t.Fatalf("Evict: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "d2r")); !os.IsNotExist(err) {
		t.Fatalf("game cache dir still exists after Evict: %v", err)
	}
}

func TestCache_Evict_MissingIsNoop(t *testing.T) {
	cache := NewCache(t.TempDir())
	if err := cache.Evict("d2r"); err != nil {
		t.Fatalf("Evict missing game: %v", err)
	}
}

func TestCache_Evict_RejectsUnsafeGameIDs(t *testing.T) {
	cache := NewCache(t.TempDir())
	for _, gameID := range []string{"", ".", "..", "a/b", `a\b`} {
		if err := cache.Evict(gameID); err == nil {
			t.Errorf("Evict(%q) = nil, want error", gameID)
		}
	}
}

func TestCache_UpdateVersion(t *testing.T) {
	dir := t.TempDir()
	cache := NewCache(dir)

	wasm := []byte("wasm data")
	sig := []byte("sig data")
	if err := cache.Write("d2r", "1.0.0", wasm, sig); err != nil {
		t.Fatalf("Write: %v", err)
	}

	if err := cache.UpdateVersion("d2r", "2.0.0", "deadbeef"); err == nil || !cache.HasVersion("d2r", "1.0.0") {
		t.Fatal("invalid retag changed the cache or succeeded")
	}
	newHash := fmt.Sprintf("%x", sha256.Sum256(wasm))
	if err := cache.UpdateVersion("d2r", "2.0.0", newHash); err != nil {
		t.Fatalf("UpdateVersion: %v", err)
	}

	// The version advances.
	if !cache.HasVersion("d2r", "2.0.0") {
		t.Error("version should be 2.0.0 after UpdateVersion")
	}
	if cache.HasVersion("d2r", "1.0.0") {
		t.Error("version should no longer be 1.0.0")
	}

	// The digest still describes the original binary.
	if got := cache.SHA256("d2r"); got != newHash {
		t.Errorf("SHA256 = %q, want %q", got, newHash)
	}

	// The WASM and signature remain unchanged.
	gotWasm, gotSig, _, err := cache.Read("d2r")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if string(gotWasm) != "wasm data" {
		t.Errorf("wasm = %q, want %q (should be unchanged)", gotWasm, "wasm data")
	}
	if string(gotSig) != "sig data" {
		t.Errorf("sig = %q, want %q (should be unchanged)", gotSig, "sig data")
	}
}

func TestDefaultCacheDir_EnvOverride(t *testing.T) {
	t.Setenv("SAVECRAFT_CACHE_DIR", "/tmp/custom-cache")
	got := DefaultCacheDir("savecraft")
	if got != "/tmp/custom-cache" {
		t.Errorf("DefaultCacheDir = %q, want /tmp/custom-cache", got)
	}
}

func TestDefaultCacheDir_Default(t *testing.T) {
	t.Setenv("SAVECRAFT_CACHE_DIR", "")
	got := DefaultCacheDir("savecraft")
	if got == "" {
		t.Error("DefaultCacheDir returned empty string")
	}
}

func TestDefaultCacheDir_XDGDataHome(t *testing.T) {
	t.Setenv("SAVECRAFT_CACHE_DIR", "")
	t.Setenv("XDG_DATA_HOME", "/tmp/xdg-test")
	got := DefaultCacheDir("savecraft")
	want := "/tmp/xdg-test/savecraft/plugins"
	if got != want {
		t.Errorf("DefaultCacheDir = %q, want %q", got, want)
	}
}

func TestDefaultCacheDir_XDGDataHome_Staging(t *testing.T) {
	t.Setenv("SAVECRAFT_CACHE_DIR", "")
	t.Setenv("XDG_DATA_HOME", "/tmp/xdg-test")
	got := DefaultCacheDir("savecraft-staging")
	want := "/tmp/xdg-test/savecraft-staging/plugins"
	if got != want {
		t.Errorf("DefaultCacheDir = %q, want %q", got, want)
	}
}

func writeFlatCache(t *testing.T, dir, gameID, version string, wasm, sig []byte) {
	t.Helper()
	path := filepath.Join(dir, gameID)
	if err := os.MkdirAll(path, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"parser.wasm": wasm, "parser.wasm.sig": sig,
		"version.txt": []byte(version + "\n"), "sha256.txt": fmt.Appendf(nil, "%x\n", sha256.Sum256(wasm)),
	} {
		if err := os.WriteFile(filepath.Join(path, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCache_InterruptedPromotion(t *testing.T) {
	for _, layout := range []string{"first install", "legacy", "current"} {
		t.Run(layout, func(t *testing.T) {
			dir := t.TempDir()
			cache := NewCache(dir)
			old, sig := []byte("old"), []byte("old signature")
			switch layout {
			case "legacy":
				writeFlatCache(t, dir, "game", "1", old, sig)
			case "current":
				if err := cache.Write("game", "1", old, sig); err != nil {
					t.Fatal(err)
				}
			}
			checkPrevious := func() {
				t.Helper()
				g, err := NewCache(dir).read("game")
				if layout == "first install" {
					if err == nil {
						t.Fatal("unpublished install visible after restart")
					}
					return
				}
				if err != nil || g.Version != "1" || string(g.wasm) != "old" ||
					string(g.Signature) != "old signature" || g.SHA256 != fmt.Sprintf("%x", sha256.Sum256(old)) {
					t.Fatalf("previous generation changed: %+v, %v", g, err)
				}
			}
			next := generation{Version: "2", wasm: []byte("new"), Signature: []byte("new signature"),
				SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("new")))}
			stage, err := cache.stage("game", next)
			if err != nil {
				t.Fatal(err)
			}
			checkPrevious()
			if err := os.Truncate(stage.path, 5); err != nil {
				t.Fatal(err)
			}
			checkPrevious()
			stage.discard()
			if err := stage.promote(); err == nil {
				t.Fatal("promoting missing stage succeeded")
			}
			checkPrevious()
			if err := cache.Write("game", "2", next.wasm, next.Signature); err != nil {
				t.Fatal(err)
			}
			g, err := NewCache(dir).read("game")
			if err != nil || g.Version != "2" || g.SHA256 != next.SHA256 ||
				string(g.wasm) != "new" || string(g.Signature) != "new signature" {
				t.Fatalf("replacement: %+v, %v", g, err)
			}
		})
	}
}

// Exercise the first registry push after upgrading a profile whose installer
// used a relative XDG value and whose flat parser has no digest sidecar.
func TestLegacyCacheAfterUpgrade(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", "relative")
	dir := linuxCacheDir("savecraft")
	if dir != filepath.Join(home, ".local", "share", "savecraft", "plugins") {
		t.Fatalf("unexpected fallback cache %q", dir)
	}
	pub, priv := generateTestKeys(t)
	wasm := []byte("previous signed parser")
	sig, hash := signAndHash(t, priv, wasm)
	writeFlatCache(t, dir, "d2r", "1.0.0", wasm, sig)
	game := filepath.Join(dir, "d2r")
	if err := os.Remove(filepath.Join(game, "sha256.txt")); err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistry{manifest: map[string]PluginInfo{
		"d2r": {GameID: "d2r", Version: "2.0.0", SHA256: hash, URL: pluginURL},
	}}
	cache := NewCache(dir)
	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	if _, err := mgr.ActivateAvailable(t.Context(), "d2r", "3.0.0"); err == nil || !cache.HasVersion("d2r", "1.0.0") {
		t.Fatal("unconfirmed push changed flat parser")
	}
	for range 2 {
		if _, err := mgr.ActivateAvailable(t.Context(), "d2r", "2.0.0"); err != nil {
			t.Fatal(err)
		}
	}
	if !cache.HasVersion("d2r", "2.0.0") || cache.SHA256("d2r") != hash || len(loader.loaded) != 1 {
		t.Fatal("expected one activation with a restored digest and no download")
	}
	// A damaged published generation must not silently roll back to the
	// superseded flat files, or allow them to be re-tagged on restart.
	for _, header := range []string{"truncated", "invalid\nbody"} {
		if err := os.WriteFile(filepath.Join(game, generationFile), []byte(header), 0o600); err != nil {
			t.Fatal(err)
		}
		restarted := NewCache(dir)
		if restarted.HasVersion("d2r", "1.0.0") || restarted.SHA256("d2r") != "" ||
			restarted.UpdateVersion("d2r", "3.0.0", hash) == nil {
			t.Fatal("damaged generation exposed the old parser")
		}
	}
}
func TestCacheRejectsUnterminatedHeader(t *testing.T) {
	cache := NewCache(t.TempDir())
	writeFlatCache(t, cache.dir, "game", "old", []byte("old"), nil)
	path := filepath.Join(cache.dir, "game", generationFile)
	if err := os.WriteFile(path, []byte(`{"version":"new"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if cache.HasVersion("game", "new") || cache.HasVersion("game", "old") {
		t.Fatal("unterminated header exposed a version")
	}
	if _, err := cache.read("game"); err == nil {
		t.Fatal("accepted unterminated header")
	}
}

func TestCacheSparseGenerationOnRestart(t *testing.T) {
	dir := t.TempDir()
	pub, priv := generateTestKeys(t)
	wasm := []byte("previous parser")
	sig, hash := signAndHash(t, priv, wasm)
	writeFlatCache(t, dir, "d2r", "1.0.0", wasm, sig)
	reg := &fakeRegistry{manifest: map[string]PluginInfo{
		"d2r": {GameID: "d2r", Version: "1.0.0", SHA256: hash, URL: pluginURL},
	}}
	path := filepath.Join(dir, "d2r", generationFile)
	for _, tc := range []struct {
		header string
		size   int64
		want   string
	}{
		{"", 8, "read cache header"},
		{"", 1 << 30, "read cache header"},
		{"{}\n", 1 << 30, "invalid cached wasm digest"},
	} {
		if err := os.WriteFile(path, []byte(tc.header), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, tc.size); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			loader := &fakeLoader{}
			mgr := NewManager(reg, NewCache(dir), loader, pub, testLogger())
			err := mgr.EnsurePlugin(t.Context(), "d2r")
			if err == nil || !strings.Contains(err.Error(), tc.want) || len(loader.loaded) != 0 {
				t.Fatalf("size %d: expected %q and no activation, got %v, loaded %d",
					tc.size, tc.want, err, len(loader.loaded))
			}
		}
	}
}

func TestCacheSignedRoundTripAndTruncation(t *testing.T) {
	dir := t.TempDir()
	pub, priv := generateTestKeys(t)
	wasm := []byte("signed parser")
	sig, hash := signAndHash(t, priv, wasm)
	// The removal header budget is not a runtime limit on a signed contract.
	next := generation{Version: "1", Signature: sig, SHA256: hash, wasm: wasm,
		Contract: &inputContract{Unit: "directory", Members: []string{strings.Repeat("a", 65536)}}}
	cache := NewCache(dir)
	stage, err := cache.stage("game", next)
	if err != nil {
		t.Fatal(err)
	}
	if err := stage.promote(); err != nil {
		t.Fatal(err)
	}
	got, err := cache.read("game")
	if err != nil || got.Contract == nil || len(got.Contract.Members) != 1 ||
		got.Contract.Members[0] != next.Contract.Members[0] ||
		!ed25519.Verify(pub, got.wasm, got.Signature) {
		t.Fatalf("signed round trip: %v", err)
	}
	path := filepath.Join(dir, "game", generationFile)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int64{info.Size() - 1, info.Size() + 1} {
		if err := os.Truncate(path, size); err != nil {
			t.Fatal(err)
		}
		if _, err := cache.read("game"); err == nil {
			t.Fatal("accepted changed extent")
		}
	}
}
