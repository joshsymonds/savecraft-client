package runner

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	"github.com/joshsymonds/savecraft-client/internal/signing"
)

type parserRegistry struct {
	key       ed25519.PrivateKey
	version   string
	wasm, sig []byte
}

func (r *parserRegistry) FetchManifest(context.Context) (map[string]pluginmgr.PluginInfo, error) {
	body := fmt.Appendf(nil, `{"plugins":{"echo":{"version":%q,"sha256":"%x","url":"echo"}}}`,
		r.version, sha256.Sum256(r.wasm))
	pub, ok := r.key.Public().(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("invalid fixture key")
	}
	return pluginmgr.ParseSignedManifest(pub, body, signing.Sign(r.key, body))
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

type closeRecorder struct {
	wazero.CompiledModule
	calls int
}

func (m *closeRecorder) Close(ctx context.Context) error {
	m.calls++
	return m.CompiledModule.Close(ctx)
}

func TestActivationRequiresWASICommand(t *testing.T) {
	ctx := t.Context()
	pub, priv, err := signing.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	wr, err := NewWazeroRunner(ctx, WithVerifier(pub))
	if err != nil {
		t.Fatal(err)
	}
	defer wr.Close(ctx)
	reg := &parserRegistry{key: priv, version: "1", wasm: buildPlugin(t, pluginPath("echo"))}
	reg.sig = signing.Sign(priv, reg.wasm)
	cache := pluginmgr.NewCache(t.TempDir())
	mgr := pluginmgr.NewManager(reg, cache, wr, pub, slog.New(slog.DiscardHandler))
	if err := mgr.EnsurePlugin(ctx, "echo"); err != nil {
		t.Fatal(err)
	}
	previous := wr.modules["echo"]
	const (
		header      = "\x00asm\x01\x00\x00\x00"
		exportStart = "\x03\x02\x01\x00\x07\x0a\x01\x06_start\x00\x00"
	)
	for name, module := range map[string]string{
		"missing": header,
		// (func (export "_start") (param i32))
		"parameter": header + "\x01\x05\x01\x60\x01\x7f\x00" + exportStart + "\x0a\x04\x01\x02\x00\x0b",
		// (func (export "_start") (result i32) i32.const 0)
		"result": header + "\x01\x05\x01\x60\x00\x01\x7f" + exportStart + "\x0a\x06\x01\x04\x00\x41\x00\x0b",
	} {
		t.Run(name, func(t *testing.T) {
			reg.version, reg.wasm = "2", []byte(module)
			reg.sig = signing.Sign(priv, reg.wasm)
			changes, err := mgr.CheckForUpdates(ctx)
			batch, ok := errors.AsType[*pluginmgr.UpdateError](err)
			if !ok || len(batch.Unwrap()) != 1 || !strings.Contains(batch.Unwrap()[0].Error(), "_start") ||
				len(changes) != 0 {
				t.Fatalf("expected _start rejection, got changes=%v err=%v", changes, err)
			}
			if wr.modules["echo"] != previous || !cache.HasVersion("echo", "1") {
				t.Fatal("rejected command replaced v1")
			}
			state, err := wr.Run(ctx, "echo", "sample.sav", []byte("sample"), nil)
			if err != nil || state.Summary != "sample" {
				t.Fatalf("echo after rejection: %v, %v", state, err)
			}
		})
	}
}

func TestActivationSurvivesFailedCompileAndRestart(t *testing.T) {
	ctx := t.Context()
	pub, priv, err := signing.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	reg := &parserRegistry{key: priv, version: "1", wasm: buildPlugin(t, pluginPath("echo"))}
	reg.sig = signing.Sign(priv, reg.wasm)
	// Replace an equal-length literal to preserve the WASM data layout.
	const (
		v1Description = "Raw file content"
		v2Description = "New file content"
	)
	v2 := bytes.Replace(reg.wasm, []byte(v1Description), []byte(v2Description), 1)
	if bytes.Equal(v2, reg.wasm) {
		t.Fatal("echo fixture missing v1 content description")
	}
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
		readyErr := mgr.EnsurePlugin(ctx, "echo")
		var retained *pluginmgr.RetainedError
		if reg.version == "2" {
			if !errors.As(readyErr, &retained) || retained.Version != "1" {
				t.Fatalf("expected retained v1 on restart, got %v", readyErr)
			}
		} else if readyErr != nil {
			t.Fatal(readyErr)
		}
		return wr, mgr
	}
	run := func(wr *WazeroRunner, wantDescription string, onStatus func(string)) {
		t.Helper()
		state, err := wr.Run(ctx, "echo", "sample.sav", []byte("sample"), onStatus)
		if err != nil || state.Summary != "sample" {
			t.Fatalf("echo: %v, %v", state, err)
		}
		if got := state.Sections["content"].Description; got != wantDescription {
			t.Fatalf("echo content description = %q, want %q", got, wantDescription)
		}
	}
	wr, mgr := start()
	run(wr, v1Description, nil)
	reg.version = "2"
	reg.wasm = v2
	reg.sig = signing.Sign(priv, reg.wasm)
	if changes, err := mgr.CheckForUpdates(ctx); err == nil || len(changes) != 0 {
		t.Fatalf("expected compile failure and no activation: %v, %v", changes, err)
	}
	run(wr, v1Description, nil)
	if err := wr.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if !pluginmgr.NewCache(dir).HasVersion("echo", "1") {
		t.Fatal("lost v1 on disk")
	}

	// A fresh runner must still be able to start while v2 is broken.
	wr, mgr = start()
	run(wr, v1Description, nil)
	previous := wr.modules["echo"]
	fail := errors.New("rename failed")
	err = wr.LoadPluginWithCommit(ctx, "echo", reg.wasm, reg.sig, func() error { return fail })
	if !errors.Is(err, fail) || wr.modules["echo"] != previous {
		t.Fatalf("failed promotion: %v", err)
	}
	v1 := &closeRecorder{CompiledModule: previous.compiled}
	run(wr, v1Description, func(string) {
		// Wait until wazero has instantiated the real module before wrapping it.
		previous.compiled = v1
		changes, err := mgr.CheckForUpdates(ctx)
		if err != nil || len(changes) != 1 || changes[0].Version != "2" {
			t.Errorf("retry: %v, %v", changes, err)
		}
		if v1.calls != 0 {
			t.Error("v1 closed during parse")
		}
	})
	if v1.calls != 1 {
		t.Fatalf("v1 Close calls after parse = %d, want 1", v1.calls)
	}
	if wr.modules["echo"] == previous || !pluginmgr.NewCache(dir).HasVersion("echo", "2") {
		t.Fatal("swap did not publish v2")
	}
	run(wr, v2Description, nil)
}
