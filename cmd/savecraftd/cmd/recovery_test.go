package cmd

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

func TestReinstallPreservesIdentity(t *testing.T) {
	t.Setenv(envUUID, "original")
	var status atomic.Int32
	server := sync.OnceValue(func() string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/verify" || r.Header.Get("Authorization") != "Bearer old" {
				t.Error("unexpected verification request")
			}
			code := status.Load()
			if code < 0 {
				panic(http.ErrAbortHandler) // Drop the connection without an HTTP response.
			}
			w.WriteHeader(int(code))
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	})
	for _, tc := range []struct {
		name                    string
		status                  int32
		failRegister, failWrite bool
	}{
		{"timeout", 0, false, false}, {"offline", -1, false, false}, {"forbidden", 403, false, false}, {"rate limited", 429, false, false}, {"unavailable", 503, false, false},
		{"invalid registration failed", 401, true, false}, {"invalid write failed", 401, false, true}, {"invalid replacement", 401, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			cfg := newTestSetupConfig(t, &buf)
			cfg.authToken = "old"
			prior := "SAVECRAFT_AUTH_TOKEN=old\nSAVECRAFT_SOURCE_UUID=original\nSAVECRAFT_SOURCE_ID=gaming pc\nOTHER=one=two\n"
			if err := os.WriteFile(cfg.envPath, []byte(prior), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.status != 0 {
				status.Store(tc.status)
				cfg.serverURL = server()
			}
			deps := newWorkingSetupDeps()
			verified := false
			deps.verifyToken = func(ctx context.Context, serverURL, token string) error {
				verified = true
				if tc.status == 0 {
					return context.DeadlineExceeded
				}
				return httpVerifyToken(ctx, serverURL, token)
			}
			register := deps.register
			called := false
			deps.register = func(ctx context.Context, s, h string) (*registerResult, error) {
				called = true
				if tc.failRegister {
					return nil, errors.New("offline")
				}
				return register(ctx, s, h)
			}

			record := deps.writeEnv
			deps.writeEnv = func(path string, vars map[string]string) error {
				if err := envfile.Write(path, vars); err != nil {
					return err
				}
				return record(path, vars)
			}
			if tc.failWrite {
				deps.writeEnv = func(string, map[string]string) error { return errors.New("disk full") }
			}
			err := runSetup(t.Context(), cfg, deps)
			if (err != nil) != (tc.failRegister || tc.failWrite) {
				t.Errorf("setup error = %v", err)
			}
			if !verified {
				t.Error("skipped verification")
			}
			if called != (tc.status == 401) {
				t.Errorf("registered = %v after %d", called, tc.status)
			}
			data, err := os.ReadFile(cfg.envPath)
			if err != nil {
				t.Fatal(err)
			}
			if tc.status != 401 || tc.failRegister || tc.failWrite {
				if string(data) != prior {
					t.Fatal("credentials changed despite inconclusive or failed replacement")
				}
			} else {
				vars, err := envfile.Read(cfg.envPath)
				if err != nil || vars["OTHER"] != "one=two" || vars["SAVECRAFT_SOURCE_ID"] != "gaming pc" ||
					vars[envAuthToken] != "sct_test123" ||
					vars["SAVECRAFT_SOURCE_UUID"] != "source_test123" {
					t.Fatal("replacement lost settings or failed to rotate credentials")
				}
			}
		})
	}
}

func TestSetupWaitsForPairingEvidence(t *testing.T) {
	var buf bytes.Buffer
	cfg := newTestSetupConfig(t, &buf)
	cfg.authToken = "existing"
	deps := newWorkingSetupDeps()
	count := 0
	deps.link = func(context.Context) (*localapi.LinkResponse, int, error) {
		count++
		if count == 1 {
			return &localapi.LinkResponse{}, 404, nil
		}
		if count == 2 {
			return &localapi.LinkResponse{
				LinkCode:  "expired",
				LinkURL:   "expired",
				ExpiresAt: time.Now().Add(-time.Hour).Format(time.RFC3339),
			}, 200, nil
		}
		return &localapi.LinkResponse{
			LinkCode:  "fresh",
			LinkURL:   "https://example.invalid/fresh",
			ExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339),
		}, 200, nil
	}
	if err := runSetup(t.Context(), cfg, deps); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "Link code: fresh") || strings.Contains(buf.String(), "Already linked") {
		t.Fatal(buf.String())
	}
}

func TestRejectPartialRegistration(t *testing.T) {
	for _, result := range []*registerResult{nil, {Token: "new"}, {SourceUUID: "uuid"}, {Token: "new\nOTHER=overwrite", SourceUUID: "uuid"}} {
		path := filepath.Join(t.TempDir(), "env")
		if err := os.WriteFile(path, []byte("OTHER=intact\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := persistRegistration(path, "https://example.invalid", result, envfile.Write); err == nil {
			t.Error("accepted invalid credentials")
		}
		data, err := os.ReadFile(path)
		if err != nil || string(data) != "OTHER=intact\n" {
			t.Error("invalid registration changed the file")
		}
	}
}

func TestSetupRequiresCurrentReadyDaemon(t *testing.T) {
	for _, boot := range []localapi.BootResponse{
		{State: localapi.StateRunning, Linked: true, Version: "old"},
		{State: localapi.StateStarting, Version: "new"},
		{State: localapi.StateRegistering, Version: "new"},
	} {
		var buf bytes.Buffer
		cfg := newTestSetupConfig(t, &buf)
		cfg.version = "new"
		cfg.authToken = "existing"
		deps := newWorkingSetupDeps()
		deps.boot = func(context.Context) (*localapi.BootResponse, error) { return &boot, nil }
		if err := runSetup(t.Context(), cfg, deps); err == nil || strings.Contains(buf.String(), "Already linked") {
			t.Fatal("setup accepted stale or unready process")
		}
	}
}

func TestSetupRejectsDifferentSavedIdentity(t *testing.T) {
	t.Setenv(envUUID, "original")
	for _, override := range []string{"token", "origin", "concurrent"} {
		t.Run(override, func(t *testing.T) {
			var output bytes.Buffer
			cfg := newTestSetupConfig(t, &output)
			cfg.authToken = "saved"
			prior := "SAVECRAFT_AUTH_TOKEN=saved\nSAVECRAFT_SERVER_URL=" + cfg.serverURL + "\nSAVECRAFT_SOURCE_UUID=original\n"
			if err := os.WriteFile(cfg.envPath, []byte(prior), 0600); err != nil {
				t.Fatal(err)
			}
			switch override {
			case "token":
				cfg.authToken = "override"
			case "origin":
				cfg.serverURL = "https://other.invalid"
			}
			deps := newWorkingSetupDeps()
			deps.verifyToken = func(context.Context, string, string) error {
				if override == "concurrent" {
					prior = "SAVECRAFT_AUTH_TOKEN=changed\n"
					if err := os.WriteFile(cfg.envPath, []byte(prior), 0600); err != nil {
						t.Fatal(err)
					}
				}
				return errTokenRejected
			}
			deps.writeEnv = envfile.Write
			if err := runSetup(t.Context(), cfg, deps); err == nil {
				t.Error("accepted unverified saved identity")
			}
			if override == "concurrent" && !strings.Contains(prior, "=changed") {
				t.Fatal("skipped concurrent rewrite")
			}
			data, err := os.ReadFile(cfg.envPath)
			if err != nil || string(data) != prior {
				t.Fatal("lost saved credentials")
			}
		})
	}
}

func TestReplacementDoesNotAcceptOldDaemon(t *testing.T) {
	var output bytes.Buffer
	cfg := newTestSetupConfig(t, &output)
	cfg.authToken = "rejected"
	deps := newWorkingSetupDeps()
	deps.verifyToken = func(context.Context, string, string) error { return errTokenRejected }
	deps.boot = func(context.Context) (*localapi.BootResponse, error) {
		return &localapi.BootResponse{State: localapi.StateRunning, Linked: true}, nil
	}
	if err := runSetup(t.Context(), cfg, deps); err == nil || strings.Contains(output.String(), "Already linked") {
		t.Fatal(output.String())
	}
}

func TestSetupPendingAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var output bytes.Buffer
		cfg := newTestSetupConfig(t, &output)
		cfg.authToken = "existing"
		deps := newWorkingSetupDeps()
		deps.sleep = time.Sleep
		deps.link = func(context.Context) (*localapi.LinkResponse, int, error) {
			time.Sleep(300 * time.Millisecond)
			return &localapi.LinkResponse{State: localapi.StateRunning}, http.StatusServiceUnavailable, nil
		}
		if err := runSetup(
			t.Context(),
			cfg,
			deps,
		); err != nil ||
			!strings.Contains(output.String(), "confirmation pending") {
			t.Fatalf("%v %s", err, output.String())
		}
	})
}

func TestConcurrentRegistration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "env")
	saved := map[string]string{envAuthToken: "old"}
	if err := envfile.Write(path, saved); err != nil {
		t.Fatal(err)
	}
	const origin = "https://example.invalid"
	// A second setup reaches publication while the first is past its
	// identity check. Only one registration may make it to disk.
	publish := func(path string, vars map[string]string) error {
		other := &registerResult{Token: "b", SourceUUID: "second"}
		if err := saveRegistration(path, origin, other, envfile.Write, saved, "B"); err == nil {
			t.Error("competing setup published an identity")
		}
		return envfile.Write(path, vars)
	}
	first := &registerResult{Token: "a", SourceUUID: "first"}
	if err := saveRegistration(path, origin, first, publish, saved, "A"); err != nil {
		t.Fatal(err)
	}
	if err := saveRegistration(path, origin, first, envfile.Write, saved, "C"); err == nil {
		t.Error("stale snapshot accepted after publication")
	}
	if vars, err := envfile.Read(path); err != nil || vars[envGeneration] != "A" || vars[envUUID] != "first" {
		t.Fatal("lost first registration", err)
	}
}

func TestStandaloneQuotedSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "env")
	const cache = "SAVECRAFT_CACHE_DIR"
	const port = "SAVECRAFT_STATUS_PORT"
	t.Setenv(cache, "")
	t.Setenv(port, "")
	data := []byte("SAVECRAFT_CACHE_DIR= \"/home/deck/plugin cache\"\nSAVECRAFT_STATUS_PORT='19182'\n")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadEnvFileDefaultsFromPath(path); err != nil {
		t.Fatal(err)
	}
	if os.Getenv(cache) != "/home/deck/plugin cache" || os.Getenv(port) != "19182" {
		t.Fatalf("cache %q, port %q", os.Getenv(cache), os.Getenv(port))
	}
}

func TestSetupSavedServerHostCase(t *testing.T) {
	const saved = "https://api.example.invalid:443/Profile"
	for _, tc := range []struct {
		server string
		accept bool
	}{
		{"https://API.example.invalid:443/Profile", true},
		{"https://API.example.invalid:443/profile", false},
		{"https://API.example.invalid/Profile", true},
		{"https://api.example.invalid/Profile", true},
		{"https://API.example.invalid:9443/Profile", false},
		{"wss://API.example.invalid:443/Profile", false},
		{"HTTPS://API.example.invalid:443/Profile", false},
		{"https://API.example.invalid:443/Profile?", false},
		{"https://other.example.invalid:443/Profile", false},
	} {
		t.Run(tc.server, func(t *testing.T) {
			t.Setenv(envServerURL, tc.server)
			t.Setenv(envAuthToken, "")
			t.Setenv(envUUID, "")
			var output bytes.Buffer
			cfg := newTestSetupConfig(t, &output)
			prior := "SAVECRAFT_AUTH_TOKEN=saved\nSAVECRAFT_SOURCE_UUID=original\nSAVECRAFT_SERVER_URL=" + saved + "\n"
			if err := os.WriteFile(cfg.envPath, []byte(prior), 0600); err != nil {
				t.Fatal(err)
			}
			if err := loadEnvFileDefaultsFromPath(cfg.envPath); err != nil {
				t.Fatal(err)
			}
			cfg.serverURL, cfg.authToken = os.Getenv(envServerURL), os.Getenv(envAuthToken)
			deps := newWorkingSetupDeps()
			verified := false
			deps.verifyToken = func(_ context.Context, server, token string) error {
				verified = true
				if token != "saved" || server != saved {
					t.Error("wrong credentials or server")
				}
				return nil
			}
			err := runSetup(t.Context(), cfg, deps)
			if (err == nil) != tc.accept || verified != tc.accept {
				t.Errorf("setup error = %v, verified = %v", err, verified)
			}
			if data, err := os.ReadFile(cfg.envPath); err != nil || string(data) != prior {
				t.Fatal("changed existing registration")
			}
		})
	}
}
