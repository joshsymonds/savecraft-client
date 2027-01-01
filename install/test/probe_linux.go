//go:build linux && savecraft_fixture

// This synthetic daemon is only for the disposable guest in systemd-vm.sh.
// It uses the real service, plugin loader and updater without cloud access.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	"github.com/joshsymonds/savecraft-client/internal/runner"
	"github.com/joshsymonds/savecraft-client/internal/selfupdate"
	"github.com/joshsymonds/savecraft-client/internal/selfupdate/handoff"
	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

var version string

// Minimal valid command for the activation and cache probe.
// (module (func (export "_start")))
var wasm = []byte("\x00asm\x01\x00\x00\x00" +
	"\x01\x04\x01\x60\x00\x00\x03\x02\x01\x00" +
	"\x07\x0a\x01\x06_start\x00\x00\x0a\x04\x01\x02\x00\x0b")

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

type registry struct{ key ed25519.PrivateKey }

func (registry) FetchManifest(context.Context) (map[string]pluginmgr.PluginInfo, error) {
	return map[string]pluginmgr.PluginInfo{"fixture": {Version: "1", URL: "fixture", SHA256: fmt.Sprintf("%x", sha256.Sum256(wasm))}}, nil
}
func (r registry) Download(_ context.Context, url string) ([]byte, error) {
	if version != "1.0" {
		return nil, errors.New("cache not reused")
	}
	if url == "fixture.sig" {
		return ed25519.Sign(r.key, wasm), nil
	}
	return wasm, nil
}

type probeLoader struct {
	runner    *runner.WazeroRunner
	activated bool
}

func (l *probeLoader) LoadPluginWithCommit(ctx context.Context, gameID string, module, sig []byte, commit func() error) error {
	if err := l.runner.LoadPluginWithCommit(ctx, gameID, module, sig, commit); err != nil {
		return err
	}
	l.activated = gameID == "fixture"
	return nil
}

func exercise(ctx context.Context) {
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), "forbidden"), nil, 0600); !errors.Is(err, syscall.EROFS) {
		log.Fatalf("home not protected: %v", err)
	}
	dir := pluginmgr.DefaultCacheDir("savecraft")
	seed, err := os.ReadFile("/fixture/seed")
	check(err)
	key := ed25519.NewKeyFromSeed(seed)
	public := key.Public().(ed25519.PublicKey)
	wasmRunner, err := runner.NewWazeroRunner(ctx)
	check(err)
	loader := &probeLoader{runner: wasmRunner}
	mgr := pluginmgr.NewManager(registry{key}, pluginmgr.NewCache(dir), loader, public, slog.Default())
	check(mgr.EnsurePlugin(ctx, "fixture"))
	if !loader.activated {
		log.Fatal("fixture parser was not activated")
	}
	if version != "1.0" {
		return
	}

	next, err := os.ReadFile("/fixture/2.0")
	check(err)
	sig := ed25519.Sign(key, next)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sig" {
			w.Write(sig)
		} else {
			w.Write(next)
		}
	}))
	defer server.Close()
	updater := selfupdate.New(server.URL, public, filepath.Join(dir, "updates"), version, selfupdate.WithHTTPClient(server.Client()))
	exe, err := os.Executable()
	check(err)
	check(updater.Apply(ctx, &daemon.UpdateInfo{URL: server.URL + "/bin", SignatureURL: server.URL + "/sig", Version: "2.0", SHA256: fmt.Sprintf("%x", sha256.Sum256(next))}, exe))
}

func main() {
	if _, err := os.Stat("/fixture/disposable"); err != nil || os.Getuid() != 1200 {
		log.Fatal("guest only")
	}
	switch os.Args[1] {
	case "version":
		fmt.Println("savecraft-daemon", version)
	case "install":
		check(svcmgr.Control(svcmgr.Config{Name: "savecraft-daemon", AppName: "savecraft", Description: "Fixture"}, "install"))
	case "run":
		replacement, err := handoff.Await()
		check(err)
		check(selfupdate.WithInstance("savecraft", replacement, func() error {
			return serve(replacement)
		}))
	default:
		log.Fatal("unknown command")
	}
}

// Serve the old version until the installer has confirmed readiness. Exercise
// the production standby and publication protocol before systemd restarts it.
func serve(replacement bool) error {
	if inherited := selfupdate.InheritLifetime(); inherited != nil {
		defer inherited.Close()
	}
	ctx := context.Background()
	exercise(ctx)
	listener, err := net.Listen("tcp", "127.0.0.1:"+os.Getenv("SAVECRAFT_STATUS_PORT"))
	check(err)
	defer listener.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /boot", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Savecraft-Invocation", os.Getenv("INVOCATION_ID"))
		// Only the 3.0 installs have a seeded identity. Check what systemd passed.
		linked := version != "3.0" || (os.Getenv("XDG_CONFIG_HOME") == filepath.Join(os.Getenv("HOME"), "config files") &&
			os.Getenv("SAVECRAFT_AUTH_TOKEN") == "fixture" &&
			os.Getenv("SAVECRAFT_SOURCE_UUID") == "11111111-1111-4111-8111-111111111111")
		fmt.Fprintf(w, `{"version":"%s","state":"running","linked":%t}`, version, linked)
	})
	activate := make(chan struct{}, 1)
	if version == "1.0" {
		mux.HandleFunc("POST /activate", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			activate <- struct{}{}
		})
	}
	if replacement {
		check(handoff.Ready())
	}
	srv := &http.Server{Handler: mux}
	go func() {
		if serveErr := srv.Serve(listener); !errors.Is(serveErr, http.ErrServerClosed) {
			log.Fatal(serveErr)
		}
	}()
	<-activate
	exe, err := os.Executable()
	check(err)
	var restart selfupdate.Restart
	check(restart.Prepare(exe, true))
	check(srv.Shutdown(ctx))
	_, err = restart.Finish()
	return err
}
