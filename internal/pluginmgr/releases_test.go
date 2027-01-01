package pluginmgr

import (
	"fmt"
	"path/filepath"
	"testing"
)

func TestActiveReleases(t *testing.T) {
	pub, priv := generateTestKeys(t)
	wasm := []byte("synthetic parser")
	sig, digest := signAndHash(t, priv, wasm)
	reg := &fakeRegistry{key: priv, manifest: map[string]PluginInfo{
		"game": {Version: "3.4.5", URL: pluginURL, SHA256: digest, Name: "private-name"},
	}, files: map[string][]byte{pluginURL: wasm, pluginURL + ".sig": sig}}
	cache := NewCache(t.TempDir())
	manager := NewManager(reg, cache, &fakeLoader{}, pub, testLogger())
	if _, err := manager.Manifests(t.Context()); err != nil || manager.ActiveReleases() != (Releases{}) {
		t.Fatal("offer is not an install")
	}
	if err := manager.EnsurePlugin(t.Context(), "game"); err != nil {
		t.Fatal(err)
	}
	want := Releases{{GameID: "game", Version: "3.4.5"}}
	if manager.ActiveReleases() != want {
		t.Fatal(manager.ActiveReleases())
	}
	delete(reg.manifest, "game")
	manager = NewManager(reg, cache, &fakeLoader{}, pub, testLogger())
	if err := manager.EnsurePlugin(t.Context(), "game"); err != nil || manager.ActiveReleases() != want {
		t.Fatal(err, manager.ActiveReleases())
	}
	local := t.TempDir()
	manager.SetLocalDir(local)
	for _, id := range []string{"game", "private-person"} {
		writeSignedLocal(t, filepath.Join(local, id), priv, wasm)
		if err := manager.EnsurePlugin(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	if manager.ActiveReleases() != (Releases{}) {
		t.Fatal("published local plugin")
	}
}

func TestActiveReleaseBounds(t *testing.T) {
	var releases Releases
	signed := &PluginInfo{Version: "1", proof: &signedManifest{}}
	for _, id := range []string{"", "-bad", "local/name", "UPPER", "123456789012345678901234567890123"} {
		releases.publish(id, signed)
	}
	releases.publish("local", &PluginInfo{Version: "1"})
	releases.publish("dev", &PluginInfo{Version: "1-dev", proof: &signedManifest{}})
	if releases != (Releases{}) {
		t.Fatal(releases)
	}
	for i := 999; i >= 0; i-- {
		releases.publish(fmt.Sprintf("game-%03d", i), signed)
	}
	for i, row := range releases {
		if row.GameID != fmt.Sprintf("game-%03d", i) || row.Version != "1" {
			t.Fatal(row)
		}
	}
}
