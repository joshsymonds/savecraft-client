package pluginmgr

import (
	"bytes"
	"errors"
	"slices"
	"testing"
)

func TestActivateAvailableRetriesCachedStartup(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("cached parser")
	sig, hash := signAndHash(t, priv, wasm)
	cache := NewCache(t.TempDir())
	if err := cache.Write("d2r", "1", wasm, sig); err != nil {
		t.Fatal(err)
	}
	reg := &countingRegistry{fakeRegistry: fakeRegistry{manifest: map[string]PluginInfo{
		"d2r": {Version: "1", SHA256: hash, URL: pluginURL},
	}}}
	rejected := errors.New("compile failed")
	loader := &fakeLoader{loadErr: map[string]error{"d2r": rejected}}
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	ctx := t.Context()
	if err := mgr.EnsurePlugin(ctx, "d2r"); !errors.Is(err, rejected) {
		t.Fatalf("startup error = %v", err)
	}
	if version, err := mgr.ActivateAvailable(ctx, "d2r", "1"); version != "" || !errors.Is(err, rejected) {
		t.Fatalf("rejected notification = %q, %v", version, err)
	}

	loader.loadErr = nil
	if version, err := mgr.ActivateAvailable(ctx, "d2r", "1"); version != "1" || err != nil {
		t.Fatalf("retry = %q, %v", version, err)
	}
	if version, err := mgr.ActivateAvailable(ctx, "d2r", "1"); version != "" || err != nil {
		t.Fatalf("duplicate = %q, %v", version, err)
	}
	if reg.downloadCount != 0 || len(loader.loaded) != 3 || !cache.HasVersion("d2r", "1") {
		t.Fatalf(
			"expected two rejections then one cached load, downloads=%d loads=%v",
			reg.downloadCount,
			loader.loaded,
		)
	}
}

func TestActivateAvailableRetainsParserUntilRetry(t *testing.T) {
	pub, priv := generateTestKeys(t)
	old, next := []byte("file parser"), []byte("directory parser")
	oldSig, oldHash := signAndHash(t, priv, old)
	nextSig, nextHash := signAndHash(t, priv, next)
	cache := NewCache(t.TempDir())
	if err := cache.Write("d2r", "1", old, oldSig); err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistry{manifest: map[string]PluginInfo{"d2r": {Version: "1", SHA256: oldHash}}}
	loader := &fakeLoader{}
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	ctx := t.Context()
	if err := mgr.EnsurePlugin(ctx, "d2r"); err != nil {
		t.Fatal(err)
	}
	if loads := loader.loadedBytes["d2r"]; len(loads) != 1 || !bytes.Equal(loads[0], old) {
		t.Fatalf("expected initial v1 load, got %q", loads)
	}

	reg.manifest = map[string]PluginInfo{
		"d2r": {Version: "2", SHA256: nextHash, URL: pluginURL, Unit: "directory"},
	}
	reg.files = map[string][]byte{pluginURL: next}
	if version, err := mgr.ActivateAvailable(ctx, "d2r", "2"); version != "" || err == nil {
		t.Fatalf("missing signature = %q, %v", version, err)
	}
	var retained *RetainedError
	if err := mgr.EnsurePlugin(ctx, "d2r"); !errors.As(err, &retained) || retained.Version != "1" {
		t.Fatalf("readiness should report retained v1, got %v", err)
	}
	manifest, err := mgr.Manifests(ctx)
	if err != nil || manifest["d2r"].Version != "1" || manifest["d2r"].Unit != "" || !cache.HasVersion("d2r", "1") {
		t.Fatalf("uncommitted parser changed the save contract or cache: %v, %v", manifest, err)
	}
	// The manager may keep the active v1 or restore it from verified cache.
	beforeRetry := loader.loadedBytes["d2r"]
	if len(beforeRetry) != 1 && (len(beforeRetry) != 2 || !bytes.Equal(beforeRetry[1], old)) {
		t.Fatalf("expected only verified v1 bytes before retry, got %q", beforeRetry)
	}

	reg.files[pluginURL+".sig"] = nextSig
	if version, err := mgr.ActivateAvailable(ctx, "d2r", "2"); version != "2" || err != nil {
		t.Fatalf("retry = %q, %v", version, err)
	}
	manifest, err = mgr.Manifests(ctx)
	if err != nil || manifest["d2r"].Version != "2" || manifest["d2r"].Unit != "directory" ||
		!cache.HasVersion("d2r", "2") {
		t.Fatalf("retry did not commit v2: %v, %v", manifest, err)
	}
	loads := loader.loadedBytes["d2r"]
	if len(loads) != len(beforeRetry)+1 || !bytes.Equal(loads[len(beforeRetry)], next) {
		t.Fatalf("expected one additional v2 load after %q, got %q", beforeRetry, loads)
	}
}

func TestActivateAvailableUncachedFailureRetriesOnCheck(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("first parser")
	sig, hash := signAndHash(t, priv, wasm)
	reg := &fakeRegistry{
		manifest: map[string]PluginInfo{
			"d2r":   {Version: "1", SHA256: hash, URL: pluginURL},
			"other": {Version: "1", URL: "unrequested"},
		},
		files: map[string][]byte{pluginURL: wasm, pluginURL + ".sig": sig},
	}
	rejected := errors.New("compile failed")
	loader := &fakeLoader{loadErr: map[string]error{"d2r": rejected}}
	cache := NewCache(t.TempDir())
	mgr := NewManager(reg, cache, loader, pub, testLogger())
	ctx := t.Context()
	if version, err := mgr.ActivateAvailable(ctx, "d2r", "1"); version != "" || !errors.Is(err, rejected) {
		t.Fatalf("first notification = %q, %v", version, err)
	}
	if cache.HasVersion("d2r", "1") {
		t.Fatal("rejected parser was committed")
	}
	loader.loadErr = nil
	updated, err := mgr.CheckForUpdates(ctx)
	if err != nil || !slices.Equal(updated, []Activation{{GameID: "d2r", Version: "1"}}) ||
		!cache.HasVersion("d2r", "1") {
		t.Fatalf("retry = %v, %v", updated, err)
	}
	if updated, err = mgr.CheckForUpdates(ctx); err != nil || len(updated) != 0 || len(loader.loaded) != 2 {
		t.Fatalf("duplicate check = %v, %v, loads=%v", updated, err, loader.loaded)
	}
}
