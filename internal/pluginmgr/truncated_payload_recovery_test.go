package pluginmgr

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestTruncatedPayloadRecovery(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("synthetic parser")
	sig, hash := signAndHash(t, priv, wasm)
	setup := func(t *testing.T, offer string) (*Manager, *countingRegistry, *fakeLoader) {
		t.Helper()
		cache := NewCache(t.TempDir())
		if err := cache.Write("game", "2", wasm, sig); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(cache.dir, "game", generationFile)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, info.Size()-1); err != nil {
			t.Fatal(err)
		}
		if _, err := cache.read("game"); err == nil || !cache.HasVersion("game", "2") {
			t.Fatal("expected a rejected payload with an intact version")
		}
		reg := &countingRegistry{fakeRegistry: fakeRegistry{
			key:      priv,
			manifest: map[string]PluginInfo{"game": {Version: offer, SHA256: hash, URL: pluginURL}},
			files:    map[string][]byte{pluginURL: wasm, pluginURL + ".sig": sig},
		}}
		loader := &fakeLoader{}
		return NewManager(reg, cache, loader, pub, testLogger()), reg, loader
	}
	checkRepair := func(t *testing.T, mgr *Manager, loader *fakeLoader) {
		t.Helper()
		if loads := loader.loadedBytes["game"]; len(loads) != 1 || !bytes.Equal(loads[0], wasm) ||
			mgr.pending["game"] || mgr.active["game"].Version != "2" {
			t.Fatalf("repair: loads=%q pending=%v active=%v", loads, mgr.pending, mgr.active)
		}
		got, err := mgr.cache.read("game")
		if err != nil || got.Version != "2" || got.SHA256 != hash || !bytes.Equal(got.wasm, wasm) ||
			!bytes.Equal(got.Signature, sig) {
			t.Fatalf("repaired generation: %+v, %v", got, err)
		}
	}

	t.Run("startup", func(t *testing.T) {
		mgr, reg, loader := setup(t, "2")
		if err := mgr.EnsurePlugin(t.Context(), "game"); err != nil || reg.downloadCount != 2 {
			t.Fatalf("startup: %v, downloads=%d", err, reg.downloadCount)
		}
		checkRepair(t, mgr, loader)
	})

	t.Run("periodic retry after invalid signature", func(t *testing.T) {
		mgr, reg, loader := setup(t, "2")
		path := filepath.Join(mgr.cache.dir, "game", generationFile)
		damaged, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		reg.files[pluginURL+".sig"], _ = signAndHash(t, priv, []byte("different parser"))
		err = mgr.EnsurePlugin(t.Context(), "game")
		if err == nil || reg.downloadCount != 2 || len(loader.loaded) != 0 || !mgr.pending["game"] {
			t.Fatalf("failed repair: err=%v downloads=%d loads=%v pending=%v",
				err, reg.downloadCount, loader.loaded, mgr.pending)
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, damaged) {
			t.Fatalf("failed repair changed the generation: %v", err)
		}
		reg.files[pluginURL+".sig"] = sig
		updated, err := mgr.CheckForUpdates(t.Context())
		if err != nil || !slices.Equal(updated, []Activation{{GameID: "game", Version: "2"}}) {
			t.Fatalf("retry: %v, %v", updated, err)
		}
		checkRepair(t, mgr, loader)
	})

	t.Run("rollback refused", func(t *testing.T) {
		mgr, reg, loader := setup(t, "1")
		err := mgr.EnsurePlugin(t.Context(), "game")
		if err == nil || !strings.Contains(err.Error(), "anti-rollback") || reg.downloadCount != 0 ||
			len(loader.loaded) != 0 || !mgr.cache.HasVersion("game", "2") {
			t.Fatalf("rollback: err=%v downloads=%d loads=%v", err, reg.downloadCount, loader.loaded)
		}
	})
}
