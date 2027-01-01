package pluginmgr

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestUpdateFailuresLocalAndRegistryRetry(t *testing.T) {
	pub, priv := generateTestKeys(t)
	dir := t.TempDir()
	reg := &fakeRegistry{fetchErr: errors.New("manifest unavailable")}
	mgr := NewManager(reg, NewCache(t.TempDir()), &fakeLoader{}, pub, testLogger())
	mgr.SetLocalDir(dir)
	for _, game := range []string{"d2r", "rimworld", "other"} {
		path := filepath.Join(dir, game)
		writeSignedLocal(t, path, priv, []byte(game))
		if game != "other" {
			if err := os.Remove(filepath.Join(path, "parser.wasm.sig")); err != nil {
				t.Fatal(err)
			}
		}
	}

	updated, err := mgr.CheckForUpdates(t.Context())
	var batch interface{ FailedGames() []string }
	if !errors.As(err, &batch) || !slices.Equal(batch.FailedGames(), []string{"d2r", "rimworld"}) ||
		!errors.Is(err, reg.fetchErr) || strings.Contains(err.Error(), dir) || len(updated) != 1 {
		t.Errorf("mixed result = %v, %v, want two named failures, a manifest error and one activation", updated, err)
	}
	reg.fetchErr = nil
	for _, game := range []string{"d2r", "rimworld"} {
		writeSignedLocal(t, filepath.Join(dir, game), priv, []byte(game))
	}
	updated, err = mgr.CheckForUpdates(t.Context())
	if err != nil || len(updated) != 2 {
		t.Fatalf("retry = %v, %v", updated, err)
	}
}

func TestUpdateFailuresUnreadableCache(t *testing.T) {
	dir := t.TempDir()
	reg := &fakeRegistry{manifest: map[string]PluginInfo{"d2r": {GameID: "d2r", Version: "2.0.0"}}}
	if err := os.WriteFile(filepath.Join(dir, "d2r"), []byte("file in place of directory"), 0600); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(reg, NewCache(dir), &fakeLoader{}, nil, testLogger())
	updated, err := mgr.CheckForUpdates(t.Context())
	if err == nil || !strings.Contains(err.Error(), "d2r") || len(updated) != 0 {
		t.Fatalf("unreadable cache treated as missing: %v, %v", updated, err)
	}
}
