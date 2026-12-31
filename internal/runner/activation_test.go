package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/tetratelabs/wazero"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	"github.com/joshsymonds/savecraft-client/internal/signing"
)

type parserRegistry struct {
	version   string
	wasm, sig []byte
}

func (r *parserRegistry) FetchManifest(context.Context) (map[string]pluginmgr.PluginInfo, error) {
	return map[string]pluginmgr.PluginInfo{"echo": {
		Version: r.version, SHA256: fmt.Sprintf("%x", sha256.Sum256(r.wasm)), URL: "echo",
	}}, nil
}

func (r *parserRegistry) Download(_ context.Context, url string) ([]byte, error) {
	switch url {
	case "echo":
		return r.wasm, nil
	case "echo.sig":
		return r.sig, nil
	default:
		return nil, fmt.Errorf("unexpected download %q", url)
	}
}

// Reject the same valid, signed bytes once in each of two successive
// runtimes. Retrying must not depend on the registry publishing new bytes.
type transientCompiler struct {
	wazero.Runtime
	reject []byte
}

func (c *transientCompiler) CompileModule(ctx context.Context, wasm []byte) (wazero.CompiledModule, error) {
	if bytes.Equal(wasm, c.reject) {
		c.reject = nil
		return nil, errors.New("temporary compilation failure")
	}
	return c.Runtime.CompileModule(ctx, wasm)
}

func TestActivationSurvivesFailedCompileAndRestart(t *testing.T) {
	ctx := t.Context()
	pub, priv, err := signing.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	reg := &parserRegistry{version: "1", wasm: buildPlugin(t, pluginPath("echo"))}
	reg.sig = signing.Sign(priv, reg.wasm)
	// A custom section distinguishes v2 without changing the fixture's output.
	v2 := bytes.Clone(reg.wasm)
	v2 = append(v2, 0, 4, 2, 'v', '2', 1)
	start := func() (*WazeroRunner, *pluginmgr.Manager) {
		t.Helper()
		wr, err := NewWazeroRunner(ctx, WithVerifier(pub))
		if err != nil {
			t.Fatal(err)
		}
		wr.runtime = &transientCompiler{Runtime: wr.runtime, reject: v2}
		t.Cleanup(func() {
			if err := wr.Close(ctx); err != nil {
				t.Error(err)
			}
		})
		mgr := pluginmgr.NewManager(reg, pluginmgr.NewCache(dir), wr, pub, slog.New(slog.DiscardHandler))
		if err := mgr.EnsurePlugin(ctx, "echo"); err != nil {
			t.Fatal(err)
		}
		return wr, mgr
	}
	run := func(wr *WazeroRunner, onStatus func(string)) {
		t.Helper()
		state, err := wr.Run(ctx, "echo", "sample.sav", []byte("sample"), onStatus)
		if err != nil || state.Summary != "sample" {
			t.Fatalf("echo: %v, %v", state, err)
		}
	}
	wr, mgr := start()
	run(wr, nil)
	reg.version = "2"
	reg.wasm = v2
	reg.sig = signing.Sign(priv, reg.wasm)
	if changes, err := mgr.CheckForUpdates(ctx); err != nil || len(changes) != 0 {
		t.Fatalf("failed compile reported: %v, %v", changes, err)
	}
	run(wr, nil)
	if err := wr.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if !pluginmgr.NewCache(dir).HasVersion("echo", "1") {
		t.Fatal("lost v1 on disk")
	}

	// A fresh runner must still be able to start while v2 is broken.
	wr, mgr = start()
	run(wr, nil)
	previous := wr.modules["echo"]
	fail := errors.New("rename failed")
	err = wr.LoadPluginWithCommit(ctx, "echo", reg.wasm, reg.sig, func() error { return fail })
	if !errors.Is(err, fail) || wr.modules["echo"] != previous {
		t.Fatalf("failed promotion: %v", err)
	}
	run(wr, func(string) {
		changes, err := mgr.CheckForUpdates(ctx)
		if err != nil || len(changes) != 1 || changes[0].Version != "2" {
			t.Errorf("retry: %v, %v", changes, err)
		}
		if previous.refs.Load() != 1 {
			t.Errorf("old module released during parse")
		}
	})
	if previous.refs.Load() != 0 || wr.modules["echo"] == previous || !pluginmgr.NewCache(dir).HasVersion("echo", "2") {
		t.Fatal("swap did not retire v1 and publish v2")
	}
	run(wr, nil)
}
