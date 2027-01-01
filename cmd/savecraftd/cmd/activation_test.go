package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

func TestRepairUsesProfilePort(t *testing.T) {
	home := t.TempDir()
	for _, key := range []string{"APPDATA", "HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(key, home)
	}
	t.Setenv("SAVECRAFT_STATUS_PORT", "")
	const app = "repair-test"
	defaultDaemon := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("contacted the default port")
	}))
	defer defaultDaemon.Close()
	profile := localapi.NewServer("127.0.0.1:0", nil)
	if err := profile.BindProfile(app); err != nil {
		t.Fatal(err)
	}
	called := make(chan struct{}, 1)
	profile.SetRepairFunc(func(context.Context) (string, string, string, error) {
		called <- struct{}{}
		return "123", "https://example.invalid/link/123", time.Now().Add(time.Hour).Format(time.RFC3339), nil
	})
	if err := profile.Start("test"); err != nil {
		t.Fatal(err)
	}
	defer profile.Shutdown(t.Context())
	_, port, err := net.SplitHostPort(profile.Addr())
	if err != nil {
		t.Fatal(err)
	}
	if err = envfile.Write(envfile.EnvFilePath(app), map[string]string{"SAVECRAFT_STATUS_PORT": port}); err != nil {
		t.Fatal(err)
	}
	cmd := buildRepairCommand(app, defaultDaemon.URL[strings.LastIndex(defaultDaemon.URL, ":")+1:])
	cmd.SetArgs([]string{})
	if err = cmd.Execute(); err != nil || len(called) != 1 {
		t.Fatalf("repair did not reach selected daemon: %v", err)
	}
	profile.SetUpdatePluginsFunc(
		func(context.Context) ([]string, error) { called <- struct{}{}; return []string{"d2r"}, nil },
	)
	<-called
	plugins := buildUpdatePluginsCommand(app, defaultDaemon.URL[strings.LastIndex(defaultDaemon.URL, ":")+1:])
	plugins.SetArgs([]string{})
	if err = plugins.Execute(); err != nil || len(called) != 1 {
		t.Fatalf("update did not reach selected daemon: %v", err)
	}
}

func TestInitialSetupLinkIsConsumedOnce(t *testing.T) {
	const raw = "uuid 2030-01-01T00:00:00Z first"
	t.Setenv(setupLink, raw)
	if takeSetupLink("other") != nil {
		t.Fatal("accepted a link for another source")
	}
	t.Setenv(setupLink, raw)
	reg := takeSetupLink("uuid")
	if reg == nil || reg.LinkCode != "first" || reg.LinkCodeExpiresAt != "2030-01-01T00:00:00Z" ||
		takeSetupLink("uuid") != nil {
		t.Fatal("lost or replayed setup link")
	}
}

func TestRetryActivationWithSavedRegistration(t *testing.T) {
	var output bytes.Buffer
	cfg := newTestSetupConfig(t, &output)
	cfg.authToken = "rejected"
	t.Setenv(envUUID, "")
	if err := envfile.Write(cfg.envPath, map[string]string{envAuthToken: cfg.authToken}); err != nil {
		t.Fatal(err)
	}
	deps := newWorkingSetupDeps()
	deps.writeEnv = envfile.Write
	deps.verifyToken = func(context.Context, string, string) error { return errTokenRejected }
	var generation string
	deps.startDaemon = func(_ context.Context, reg *registerResult, expected string) error {
		if reg == nil || expected == "" {
			t.Fatal("missing replacement")
		}
		generation = expected
		return &commandError{retireAdvice, context.DeadlineExceeded}
	}
	if err := runSetup(t.Context(), cfg, deps); err == nil || !strings.Contains(err.Error(), "exit the old daemon") {
		t.Fatalf("missing shutdown guidance: %v", err)
	}
	saved, err := envfile.Read(cfg.envPath)
	if err != nil || saved[envGeneration] != generation {
		t.Fatal("lost replacement")
	}
	cfg.authToken = saved[envAuthToken]
	deps.verifyToken = func(context.Context, string, string) error { return nil }
	var active atomic.Value
	var stops atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/boot":
			fmt.Fprintf(w, `{"registrationId":%q}`, active.Load())
		case "/retire":
			if r.URL.Query().Get("registrationId") != active.Load() {
				t.Error("retirement did not target the observed registration")
			}
			stops.Add(1)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			t.Error("unexpected API call")
		}
	}))
	defer api.Close()
	deps.startDaemon = func(ctx context.Context, reg *registerResult, expected string) error {
		if reg != nil || expected != generation {
			t.Fatal("retry did not target saved registration")
		}
		_, err := shutdownStaleDaemon(ctx, localapi.NewClient(api.URL), expected)
		return err
	}
	deps.boot = func(context.Context) (*localapi.BootResponse, error) {
		return &localapi.BootResponse{State: localapi.StateRunning, Generation: generation, Linked: true}, nil
	}
	for _, id := range []string{"old", generation} {
		active.Store(id)
		if err := runSetup(t.Context(), cfg, deps); err != nil || stops.Load() != 1 {
			t.Fatalf("shutdown count %d, error %v", stops.Load(), err)
		}
	}
}
