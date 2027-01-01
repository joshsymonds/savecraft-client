package svcmgr

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	"github.com/joshsymonds/savecraft-client/internal/signing"
)

type migrationRegistry map[string]pluginmgr.PluginInfo

func (r migrationRegistry) FetchManifest(context.Context) (map[string]pluginmgr.PluginInfo, error) {
	return r, nil
}

func (migrationRegistry) Download(context.Context, string) ([]byte, error) {
	return nil, errors.New("unexpected download during cache migration")
}

func (migrationRegistry) LoadPluginWithCommit(_ context.Context, _ string, _, _ []byte, commit func() error) error {
	return commit()
}

func TestRemovalMigratedDirectoryCache(t *testing.T) {
	key, priv, err := signing.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	plugins := filepath.Join(t.TempDir(), "plugins")
	game := filepath.Join(plugins, "palworld")
	if err := os.MkdirAll(game, 0o700); err != nil {
		t.Fatal(err)
	}
	payload := []byte("synthetic wasm")
	info := pluginmgr.PluginInfo{
		Version: "1.4.0", SHA256: fmt.Sprintf("%x", sha256.Sum256(payload)), Unit: "directory",
		Members: []string{"Level.sav", "Players/*.sav"}, ExcludeDirs: []string{"backup"},
	}
	for name, data := range map[string][]byte{
		"parser.wasm": payload, "parser.wasm.sig": signing.Sign(priv, payload),
		"version.txt": []byte(info.Version + "\n"), "sha256.txt": []byte(info.SHA256 + "\n"),
	} {
		if err := os.WriteFile(filepath.Join(game, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Activation migrates the flat files and persists the manifest's input contract.
	body, err := json.Marshal(map[string]migrationRegistry{"plugins": {"palworld": info}})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := pluginmgr.ParseSignedManifest(key, body, signing.Sign(priv, body))
	if err != nil {
		t.Fatal(err)
	}
	reg := migrationRegistry(entries)
	manager := pluginmgr.NewManager(reg, pluginmgr.NewCache(plugins), reg, key, slog.Default())
	if err := manager.EnsurePlugin(t.Context(), "palworld"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(game, "parser.cache"))
	if err != nil {
		t.Fatal(err)
	}
	line, _, _ := bytes.Cut(data, []byte{'\n'})
	var header pluginHeader
	if err := json.Unmarshal(line, &header); err != nil {
		t.Fatal(err)
	}
	if header.Manifest == nil || !bytes.Equal(header.Manifest.Body, body) {
		t.Fatal("missing signed manifest after migration")
	}
	if got := header.Contract; got.Unit != info.Unit || !slices.Equal(got.Members, info.Members) ||
		!slices.Equal(got.ExcludeDirs, info.ExcludeDirs) {
		t.Fatalf("missing directory contract in %s", line)
	}
	plan := new(removalPlan)
	if err := plan.addPlugins(plugins, key); err != nil {
		t.Fatal(err)
	}
	if err := plan.cleanup(); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(game); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected both cache formats removed, remaining entries %v, err %v", entries, err)
	}
}

func TestRemovalFlatVersion(t *testing.T) {
	key, priv, err := signing.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("synthetic wasm")
	sig := signing.Sign(priv, payload)
	digest := fmt.Sprintf("%x", sha256.Sum256(payload))
	header, err := json.Marshal(pluginHeader{Version: "1.0", SHA256: digest, Signature: sig})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, version string
		removeFlat    bool
	}{
		{"release", "1.4.0\n", true},
		{"staging", "0.0.0-dev.23.a1b2c3d\n", true},
		{"unknown preview", "preview-1+build.7\n", false},
		{"single line save", "{\"slot\":1,\"inventory\":[\"key\"]}\n", false},
		{"save label", "slot-1\n", false},
		{"game save", "slot 1\n\x00\xffinventory\n", false},
		{"multiple lines", "1.0\nextra\n", false},
		{"binary", "1.0\x00\n", false},
		{"invalid UTF-8", "1.0\xff\n", false},
		{"missing LF", "1.0", false},
		{"blank", "  \n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plugins := filepath.Join(t.TempDir(), "plugins")
			game := filepath.Join(plugins, "game")
			if err := os.MkdirAll(game, 0o700); err != nil {
				t.Fatal(err)
			}
			files := map[string]string{
				"parser.wasm":     string(payload),
				"parser.wasm.sig": string(sig),
				"sha256.txt":      digest + "\n",
				"version.txt":     tc.version,
				"parser.cache":    string(header) + "\n" + string(payload),
			}
			for name, content := range files {
				if err := os.WriteFile(filepath.Join(game, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			plan := new(removalPlan)
			if err := plan.addPlugins(plugins, key); err != nil {
				t.Fatal(err)
			}
			if err := plan.cleanup(); err != nil {
				t.Fatal(err)
			}
			for name, content := range files {
				got, err := os.ReadFile(filepath.Join(game, name))
				if tc.removeFlat || name == "parser.cache" {
					if !errors.Is(err, os.ErrNotExist) {
						t.Errorf("expected %s removed, read error %v", name, err)
					}
				} else if err != nil || string(got) != content {
					t.Errorf("expected %s preserved byte-for-byte, read error %v", name, err)
				}
			}
		})
	}
}
