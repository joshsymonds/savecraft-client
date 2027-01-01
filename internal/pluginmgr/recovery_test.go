package pluginmgr

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPendingMissingPlugin(t *testing.T) {
	pub, priv := generateTestKeys(t)
	reg := &fakeRegistry{manifest: map[string]PluginInfo{}}
	mgr := NewManager(reg, NewCache(t.TempDir()), &fakeLoader{}, pub, testLogger())
	if mgr.EnsurePlugin(t.Context(), "game") == nil {
		t.Fatal("missing plugin loaded")
	}
	if _, err := mgr.CheckForUpdates(t.Context()); err == nil {
		t.Error("missing requested game reported current")
	}
	wasm := []byte("parser")
	sig, hash := signAndHash(t, priv, wasm)
	reg.manifest["game"] = PluginInfo{Version: "1", SHA256: hash, URL: pluginURL}
	reg.files = map[string][]byte{pluginURL: wasm, pluginURL + ".sig": sig}
	if got, err := mgr.CheckForUpdates(t.Context()); err != nil || len(got) != 1 || got[0].GameID != "game" {
		t.Fatalf("retry %v %v", got, err)
	}
}

func TestLegacyContractAfterRestart(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("v1 parser")
	sig, hash := signAndHash(t, priv, wasm)
	for _, unit := range []string{"file", "directory"} {
		t.Run(unit, func(t *testing.T) {
			cache := NewCache(t.TempDir())
			writeFlatCache(t, cache.dir, "game", "1", wasm, sig)
			v1 := PluginInfo{Version: "1", SHA256: hash}
			if unit == "directory" {
				v1.Unit, v1.Members, v1.ExcludeDirs = unit, []string{"world.sav"}, []string{"backup"}
			}
			reg := &fakeRegistry{key: priv, manifest: map[string]PluginInfo{"game": v1}}
			mgr := NewManager(reg, cache, &fakeLoader{}, pub, testLogger())
			if err := mgr.EnsurePlugin(t.Context(), "game"); err != nil {
				t.Fatal(err)
			}
			reg.manifest["game"] = PluginInfo{Version: "2", URL: pluginURL, Unit: "directory",
				Members: []string{"v2.sav"}, ExcludeDirs: []string{"old"}}
			mgr = NewManager(reg, cache, &fakeLoader{}, pub, testLogger())
			var retained *RetainedError
			if err := mgr.EnsurePlugin(t.Context(), "game"); !errors.As(err, &retained) || retained.Version != "1" {
				t.Fatalf("failed upgrade lost v1: %v", err)
			}
			manifest, err := mgr.Manifests(t.Context())
			got := manifest["game"]
			if err != nil || got.Version != "1" || got.Unit != v1.Unit ||
				!slices.Equal(got.Members, v1.Members) || !slices.Equal(got.ExcludeDirs, v1.ExcludeDirs) {
				t.Errorf("retained parser got the wrong contract: %+v %v", got, err)
			}
		})
	}
}

// A flat Palworld cache predates input contracts. Neither the file default
// nor the rejected upgrade's rules are evidence of what v1 accepts.
func TestUnmigratedDirectoryCache(t *testing.T) {
	pub, priv := generateTestKeys(t)
	cache := NewCache(t.TempDir())
	old, next := []byte("v1 directory parser"), []byte("v2 parser")
	sig, _ := signAndHash(t, priv, old)
	writeFlatCache(t, cache.dir, "palworld", "1.4.0", old, sig)
	sig, hash := signAndHash(t, priv, next)
	reg := &fakeRegistry{manifest: map[string]PluginInfo{"palworld": {
		Version: "2", URL: pluginURL, SHA256: hash, Unit: "directory", Members: []string{"Level.sav"},
	}}, files: map[string][]byte{pluginURL: next}} // signature temporarily unavailable
	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	var retained *RetainedError
	err := mgr.EnsurePlugin(t.Context(), "palworld")
	if err == nil || errors.As(err, &retained) || !cache.HasVersion("palworld", "1.4.0") ||
		len(loader.loaded) != 0 {
		t.Fatalf("attempted fallback without a known contract: loads=%q err=%v", loader.loadedBytes, err)
	}
	reg.files[pluginURL+".sig"] = sig
	got, err := mgr.CheckForUpdates(t.Context())
	if err != nil || !slices.Equal(got, []Activation{{GameID: "palworld", Version: "2"}}) ||
		!cache.HasVersion("palworld", "2") {
		t.Fatalf("same offer retry: %v %v", got, err)
	}
}

func TestRetainedContractAndRetag(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("parser")
	sig, hash := signAndHash(t, priv, wasm)
	cache := NewCache(t.TempDir())
	reg := &fakeRegistry{
		key: priv,
		manifest: map[string]PluginInfo{
			"game": {Version: "1", SHA256: hash, URL: pluginURL, Unit: "directory", Members: []string{"a"}},
		},
		files: map[string][]byte{pluginURL: wasm, pluginURL + ".sig": sig},
	}
	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	for range 2 {
		if err := mgr.EnsurePlugin(t.Context(), "game"); err != nil {
			t.Fatal(err)
		}
	}
	if len(loader.loaded) != 1 {
		t.Error("reloaded current verified parser")
	}
	reg.manifest = map[string]PluginInfo{
		"game": {Version: "2", SHA256: hash, URL: pluginURL, Unit: "directory", Members: []string{"b"}},
	}
	if got, err := mgr.CheckForUpdates(t.Context()); err != nil || len(got) != 1 {
		t.Errorf("changed members %v %v", got, err)
	}
	mgr = NewManager(reg, cache, loader, pub, testLogger())
	reg.manifest["game"] = PluginInfo{Version: "3", SHA256: "bad", URL: pluginURL}
	var retained *RetainedError
	if err := mgr.EnsurePlugin(t.Context(), "game"); !errors.As(err, &retained) {
		t.Fatal(err)
	}
	got, err := mgr.Manifests(t.Context())
	info := got["game"]
	if err != nil || info.Unit != "directory" || len(info.Members) != 1 || info.Members[0] != "b" {
		t.Errorf("cold fallback: %+v %v", info, err)
	}

	// Withdrawing v3 resolves the pending request. Changing the directory
	// selection still requires activation, even at v2.
	reg.manifest = map[string]PluginInfo{"game": info}
	loads := len(loader.loaded)
	updates, err := mgr.CheckForUpdates(t.Context())
	if err != nil || len(updates) != 0 || mgr.pending["game"] || len(loader.loaded) != loads {
		t.Fatalf("retained offer: updates=%v pending=%v loads=%v err=%v", updates, mgr.pending, loader.loaded, err)
	}
	info.Members = []string{"c"}
	reg.manifest = map[string]PluginInfo{"game": info}
	activated, err := mgr.ActivateAvailable(t.Context(), "game", "2")
	if err != nil || activated != "2" || len(loader.loaded) != loads+1 {
		t.Fatalf("changed v2 members: version=%q loads=%v err=%v", activated, loader.loaded, err)
	}
}

// Block staging after the initial cache lookup, even for privileged test users.
type blockStageRegistry struct {
	*fakeRegistry
	dir string
}

func (r blockStageRegistry) Download(ctx context.Context, url string) ([]byte, error) {
	if url == pluginURL+".sig" {
		if err := os.WriteFile(filepath.Join(r.dir, "game"), nil, 0600); err != nil {
			return nil, err
		}
	}
	return r.fakeRegistry.Download(ctx, url)
}

func BenchmarkCurrentCacheCheck(b *testing.B) {
	cache := NewCache(b.TempDir())
	reg := &fakeRegistry{manifest: map[string]PluginInfo{"game": {Version: "1"}}}
	if err := cache.Write("game", "1", make([]byte, 1<<20), nil); err != nil {
		b.Fatal(err)
	}
	mgr := NewManager(reg, cache, &fakeLoader{}, nil, testLogger())
	b.ReportAllocs()
	for b.Loop() {
		if got, err := mgr.CheckForUpdates(b.Context()); err != nil || len(got) != 0 {
			b.Fatal(got, err)
		}
	}
}

func makeCacheReadOnly(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0700) })
	if f, err := os.CreateTemp(dir, "probe"); err == nil {
		f.Close()
		t.Skip("test filesystem permits writes to a read-only directory")
	}
}

func TestReadOnlyFlatCacheMigratesWithoutReload(t *testing.T) {
	ctx := t.Context()
	pub, priv := generateTestKeys(t)
	wasm := []byte("directory parser")
	sig, hash := signAndHash(t, priv, wasm)
	cache := NewCache(t.TempDir())
	writeFlatCache(t, cache.dir, "game", "1", wasm, sig)
	dir := filepath.Join(cache.dir, "game")
	makeCacheReadOnly(t, dir)
	info := PluginInfo{Version: "1", SHA256: hash, Unit: "directory",
		Members: []string{"world.sav"}, ExcludeDirs: []string{"backup"}}
	reg := &countingRegistry{fakeRegistry: fakeRegistry{key: priv, manifest: map[string]PluginInfo{"game": info}}}
	loader := &fakeLoader{}
	var logs bytes.Buffer
	mgr := NewManager(reg, cache, loader, pub, warningLogger(&logs))
	if err := mgr.EnsurePlugin(ctx, "game"); err != nil {
		t.Fatal(err)
	}
	if len(loader.loaded) != 1 || !sameParser(mgr.active["game"], info) ||
		!strings.Contains(logs.String(), "migration") {
		t.Fatalf("read-only activation: loads=%v active=%v logs=%s", loader.loaded, mgr.active, &logs)
	}
	if cached, err := cache.read("game"); err != nil || cached.Contract != nil || !bytes.Equal(cached.wasm, wasm) {
		t.Fatalf("flat cache changed: %+v %v", cached, err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if got, err := mgr.CheckForUpdates(ctx); err != nil || len(got) != 0 || len(loader.loaded) != 1 ||
		reg.downloadCount != 0 {
		t.Fatalf("migration retry: %v %v loads=%v downloads=%d", got, err, loader.loaded, reg.downloadCount)
	}
	// After migration, a restart no longer needs the manifest to recover the contract.
	reg.manifest = map[string]PluginInfo{}
	restarted := NewManager(reg, cache, &fakeLoader{}, pub, testLogger())
	if err := restarted.EnsurePlugin(ctx, "game"); err != nil || !sameParser(restarted.active["game"], info) {
		t.Fatalf("restart: %v %v", restarted.active, err)
	}
}

func TestRetagReadOnlyCacheRetainsVerifiedParser(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("parser")
	sig, hash := signAndHash(t, priv, wasm)
	cache := NewCache(t.TempDir())
	v1 := &fakeRegistry{
		key:      priv,
		manifest: map[string]PluginInfo{"game": {Version: "1", SHA256: hash, URL: pluginURL}},
		files:    map[string][]byte{pluginURL: wasm, pluginURL + ".sig": sig},
	}
	if err := NewManager(v1, cache, &fakeLoader{}, pub, testLogger()).EnsurePlugin(t.Context(), "game"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cache.dir, "game")
	makeCacheReadOnly(t, dir)
	reg := &fakeRegistry{manifest: map[string]PluginInfo{"game": {Version: "2", SHA256: hash, URL: pluginURL}}}
	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	var retained *RetainedError
	err := mgr.EnsurePlugin(t.Context(), "game")
	if !errors.As(err, &retained) || retained.Version != "1" || len(loader.loaded) != 1 ||
		!cache.HasVersion("game", "1") {
		t.Fatalf("read-only retag lost v1: %v", err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if got, err := mgr.CheckForUpdates(t.Context()); err != nil || len(got) != 0 || !cache.HasVersion("game", "2") {
		t.Fatalf("retag retry: %v %v", got, err)
	}
}

func TestFallbackRequiresSignedInputContract(t *testing.T) {
	ctx := t.Context()
	pub, priv := generateTestKeys(t)
	wasm := []byte("directory parser")
	sig, hash := signAndHash(t, priv, wasm)
	info := PluginInfo{Version: "1", SHA256: hash, URL: pluginURL, Unit: "directory",
		Members: []string{"world.sav"}, ExcludeDirs: []string{"private"}}
	reg := &fakeRegistry{key: priv, manifest: map[string]PluginInfo{"game": info},
		files: map[string][]byte{pluginURL: wasm, pluginURL + ".sig": sig}}
	cache := NewCache(t.TempDir())
	if err := NewManager(reg, cache, &fakeLoader{}, pub, testLogger()).EnsurePlugin(ctx, "game"); err != nil {
		t.Fatal(err)
	}
	empty := &fakeRegistry{key: priv, manifest: map[string]PluginInfo{}}
	for name, damage := range map[string]func(*generation){
		"missing members":    func(g *generation) { g.Contract.Members = nil },
		"changed unit":       func(g *generation) { g.Contract.Unit = "file" },
		"missing exclusions": func(g *generation) { g.Contract.ExcludeDirs = nil },
		"missing proof":      func(g *generation) { g.Manifest = nil },
		"invalid signature":  func(g *generation) { g.Manifest.Signature[0] ^= 1 },
		"altered manifest and contract": func(g *generation) {
			g.Contract.Members = []string{"notes.txt"}
			g.Manifest.Body = bytes.ReplaceAll(g.Manifest.Body, []byte("world.sav"), []byte("notes.txt"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			cached, err := cache.read("game")
			if err != nil {
				t.Fatal(err)
			}
			damage(&cached)
			disk := NewCache(t.TempDir())
			stage, err := disk.stage("game", cached)
			if err != nil {
				t.Fatal(err)
			}
			if err := stage.promote(); err != nil {
				t.Fatal(err)
			}
			loader := &fakeLoader{}
			mgr := NewManager(empty, disk, loader, pub, testLogger())
			if err := mgr.EnsurePlugin(ctx, "game"); err == nil || len(loader.loaded) != 0 {
				t.Fatalf("accepted damaged input selection: %v loads=%v", err, loader.loaded)
			}
			if cached.Manifest == nil {
				// A legacy contract can migrate when a matching live offer returns.
				if err := NewManager(reg, disk, loader, pub, testLogger()).EnsurePlugin(ctx, "game"); err != nil {
					t.Fatal(err)
				}
				if err := NewManager(empty, disk, loader, pub, testLogger()).EnsurePlugin(ctx, "game"); err != nil {
					t.Fatalf("failed to restore migrated contract: %v", err)
				}
			}
		})
	}
}
