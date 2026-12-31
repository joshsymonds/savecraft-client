package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/signing"
)

// Exercise HTTPRegistry's real detached signature checks without a network.
type manifestTransport map[string][]byte

func (m manifestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	data, ok := m[r.URL.Path]
	if !ok {
		return nil, fmt.Errorf("unexpected URL %s", r.URL)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data))}, nil
}

type activationLoader struct {
	active string
	fail   bool
}

func (l *activationLoader) LoadPluginWithCommit(
	_ context.Context, _ string, wasm, _ []byte, commit func() error,
) error {
	if l.fail {
		return errors.New("transient compile failure")
	}
	if commit != nil {
		if err := commit(); err != nil {
			return err
		}
	}
	l.active = string(wasm)
	return nil
}

func TestPluginAvailableSignedRefresh(t *testing.T) {
	for _, tc := range []struct {
		name, manifest, announced, minDaemon string
		badSignature, fail, success, retag   bool
	}{
		{name: "new parser", manifest: "2", announced: "2", success: true},
		{name: "identical binary", manifest: "2", announced: "2", retag: true},
		{name: "empty version", manifest: "2"},
		{name: "duplicate", manifest: "1", announced: "1"},
		{name: "stale announcement", manifest: "2", announced: "1"},
		{name: "manifest behind", manifest: "1", announced: "2"},
		{name: "rollback", manifest: "0", announced: "0"},
		{name: "missing from manifest", announced: "2"},
		{name: "filtered", manifest: "2", announced: "2", minDaemon: "9"},
		{name: "bad manifest signature", manifest: "2", announced: "2", badSignature: true},
		{name: "transient failure", manifest: "2", announced: "2", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			pub, priv, err := signing.GenerateKeypair()
			if err != nil {
				t.Fatal(err)
			}
			files := manifestTransport{}
			publish := func(version, minimum string) {
				wasm := []byte("parser " + version)
				if tc.retag {
					wasm = []byte("parser 1")
				}
				body := fmt.Appendf(
					nil,
					`{"plugins":{"d2r":{"version":%q,"min_daemon_version":%q,"sha256":"%x","url":"https://registry.example/parser"}}}`,
					version,
					minimum,
					sha256.Sum256(wasm),
				)
				if version == "" {
					body = []byte(`{"plugins":{}}`)
				}
				files["/plugins/manifest.json"] = body
				files["/plugins/manifest.json.sig"] = signing.Sign(priv, body)
				files["/parser"] = wasm
				files["/parser.sig"] = signing.Sign(priv, wasm)
			}
			publish("1", "")
			reg := pluginmgr.NewHTTPRegistry("https://registry.example", pub,
				pluginmgr.WithHTTPClient(&http.Client{Transport: files}))
			cache := pluginmgr.NewCache(t.TempDir())
			loader := &activationLoader{}
			pm := pluginmgr.NewManager(reg, cache, loader, pub, testLogger(), pluginmgr.WithDaemonVersion("1"))
			if err := pm.EnsurePlugin(ctx, "d2r"); err != nil {
				t.Fatal(err)
			}
			ws, runner := newFakeWSClient(), d2rRunner()
			d := New(Config{Games: map[string]GameConfig{
				"d2r": {Enabled: true, SavePath: "/saves/d2r", FileExtensions: []string{".d2s"}},
			}}, d2rFS(), newFakeWatcher(), runner, ws, pm, nil, testLogger())
			d.watchedDirs["/saves/d2r"] = map[string]bool{"d2r": true}
			d.parseFailures[gamePath{"d2r", "sentinel"}] = parseFailure{gameID: "d2r"}
			d.parseFailures[gamePath{"other", "other"}] = parseFailure{gameID: "other"}
			publish(tc.manifest, tc.minDaemon)
			if tc.badSignature {
				files["/plugins/manifest.json.sig"] = []byte("bad")
			}
			loader.fail = tc.fail
			msg := &pb.PluginAvailable{GameId: "d2r", Version: tc.announced, Url: "https://ignored.example/wrong"}
			d.handlePluginAvailable(ctx, msg)

			checkUnchanged := func() {
				t.Helper()
				wantVersion := "1"
				if tc.retag {
					wantVersion = "2"
				}
				if !cache.HasVersion("d2r", wantVersion) || loader.active != "parser 1" ||
					countEventType(ws, "pluginUpdated") != 0 || len(d.pluginUpdateResetCh) != 0 ||
					d.pluginGenerations["d2r"] != 0 || len(d.parseFailures) != 2 || len(runner.calls) != 0 {
					t.Fatalf(
						"unexpected change: active=%q events=%v failures=%v",
						loader.active,
						ws.sentEventTypes(),
						d.parseFailures,
					)
				}
			}
			if !tc.success {
				checkUnchanged()
				if !tc.fail {
					return
				}
				if countEventType(ws, "pluginDownloadFailed") != 1 {
					t.Fatal("missing failure event")
				}
				if _, err := d.UpdatePlugins(ctx); err == nil {
					t.Fatal("manual check masked transient failure")
				}
				checkUnchanged()
				loader.fail = false
				d.checkPluginUpdates(ctx)
			} else {
				select {
				case <-d.pluginUpdateResetCh:
				default:
					t.Fatal("successful notification did not reset timer")
				}
			}
			// Repeated checks and duplicate notifications must be inert.
			d.checkPluginUpdates(ctx)
			d.handlePluginAvailable(ctx, msg)
			updated := ws.sentProto("pluginUpdated", 0).GetPluginUpdated()
			if updated.GetGameId() != "d2r" || updated.GetVersion() != "2" ||
				countEventType(ws, "pluginUpdated") != 1 || len(d.pluginUpdateResetCh) != 0 ||
				d.pluginGenerations["d2r"] != 1 || len(runner.calls) != 1 || runner.calls[0].GameID != "d2r" ||
				loader.active != "parser 2" || !cache.HasVersion("d2r", "2") || len(d.parseFailures) != 1 ||
				d.parseFailures[gamePath{"other", "other"}].gameID != "other" {
				t.Fatalf(
					"expected one v2 activation and rescan: update=%v calls=%v events=%v",
					updated,
					runner.calls,
					ws.sentEventTypes(),
				)
			}
		})
	}
}
