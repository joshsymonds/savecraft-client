package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

func newWorkingSetupDeps() setupDeps {
	var generation string
	return setupDeps{
		installService: func() error { return nil },
		verifyToken: func(_ context.Context, _, _ string) error {
			return nil
		},
		register: func(_ context.Context, _, _ string) (*registerResult, error) {
			return &registerResult{
				SourceUUID:        "source_test123",
				Token:             "sct_test123",
				LinkCode:          "654321",
				LinkCodeExpiresAt: time.Now().Add(20 * time.Minute).Format(time.RFC3339),
			}, nil
		},
		writeEnv: func(_ string, vars map[string]string) error { generation = vars[envGeneration]; return nil },

		startDaemon: func(context.Context, *registerResult, string) error { return nil },
		startTray:   func(_ string, _ ...string) error { return nil },
		trayReady:   func(string, string, string, string) bool { return true },
		boot: func(_ context.Context) (*localapi.BootResponse, error) {
			return &localapi.BootResponse{State: localapi.StateRunning, Version: "1.2.3", Generation: generation}, nil
		},
		link: func(_ context.Context) (*localapi.LinkResponse, int, error) {
			return &localapi.LinkResponse{
				LinkCode:  "123456",
				LinkURL:   "https://savecraft.gg/link/123456",
				ExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339),
			}, http.StatusOK, nil
		},
		sleep: func(_ time.Duration) {},
	}
}

func newTestSetupConfig(t *testing.T, output *bytes.Buffer) setupConfig {
	t.Helper()
	return setupConfig{
		serverURL:  "https://api.savecraft.gg",
		statusPort: "9182",
		envPath:    filepath.Join(t.TempDir(), "env"),
		authToken:  "",
		hostname:   "test-host",
		trayPath:   "",
		output:     output,
	}
}

func TestRunSetup(t *testing.T) {
	tests := []struct {
		name       string
		cfg        func(*setupConfig)
		deps       func(*setupDeps)
		wantErr    string
		wantOutput []string
	}{
		{
			name: "fresh install registers and shows link code",
			wantOutput: []string{
				"[1/4] Registering autostart",
				"none found, registering",
				"[2/4] Registered",
				"[3/4] Starting daemon",
				"[4/4] Waiting for daemon",
				"Link code: 123456",
				"https://savecraft.gg/link/123456",
			},
		},
		{
			name: "valid credentials skip registration and show already linked",
			cfg: func(c *setupConfig) {
				c.authToken = "sct_valid"
			},
			deps: func(d *setupDeps) {
				d.boot = func(context.Context) (*localapi.BootResponse, error) {
					return &localapi.BootResponse{State: localapi.StateRunning, Linked: true}, nil
				}
				d.link = func(_ context.Context) (*localapi.LinkResponse, int, error) {
					return &localapi.LinkResponse{
						Error: "source was already registered",
					}, http.StatusNotFound, nil
				}
			},
			wantOutput: []string{
				"Checking credentials... valid",
				"Already linked to your account",
			},
		},
		{
			name: "stale credentials re-register",
			cfg: func(c *setupConfig) {
				c.authToken = "sct_stale"
			},
			deps: func(d *setupDeps) {
				d.verifyToken = func(_ context.Context, _, _ string) error {
					return errTokenRejected
				}
			},
			wantOutput: []string{
				"verification failed, re-registering",
				"[2/4] Registered",
				"Link code: 123456",
			},
		},
		{
			name: "daemon error state returns error",
			deps: func(d *setupDeps) {
				d.boot = func(_ context.Context) (*localapi.BootResponse, error) {
					return &localapi.BootResponse{
						State: localapi.StateError,
						Error: "WebSocket connection refused",
					}, nil
				}
			},
			wantErr: "daemon startup failed, check configuration and connectivity",
		},
		{
			name: "registration does not mask startup failure",
			deps: func(d *setupDeps) {
				d.boot = func(_ context.Context) (*localapi.BootResponse, error) {
					return nil, fmt.Errorf("connection refused")
				}
				d.link = func(_ context.Context) (*localapi.LinkResponse, int, error) {
					return nil, 0, fmt.Errorf("connection refused")
				}
			},
			wantErr: "daemon not ready",
		},
		{
			name: "registration does not override pending confirmation",
			deps: func(d *setupDeps) {
				d.link = func(_ context.Context) (*localapi.LinkResponse, int, error) {
					return &localapi.LinkResponse{
						Error: "source not yet registered",
						State: localapi.StateRegistering,
					}, http.StatusServiceUnavailable, nil
				}
			},
			wantOutput: []string{"Account confirmation pending"},
		},
		{
			name: "timeout with valid credentials and daemon not responding",
			cfg: func(c *setupConfig) {
				c.authToken = "sct_valid"
			},
			deps: func(d *setupDeps) {
				d.boot = func(_ context.Context) (*localapi.BootResponse, error) {
					return nil, fmt.Errorf("connection refused")
				}
				d.link = func(_ context.Context) (*localapi.LinkResponse, int, error) {
					return nil, 0, fmt.Errorf("connection refused")
				}
			},
			wantErr: "daemon not ready",
		},
		{
			name: "timeout with valid credentials and no link code",
			cfg: func(c *setupConfig) {
				c.authToken = "sct_valid"
			},
			deps: func(d *setupDeps) {
				d.link = func(_ context.Context) (*localapi.LinkResponse, int, error) {
					return &localapi.LinkResponse{
						Error: "source not yet registered",
						State: localapi.StateRegistering,
					}, http.StatusServiceUnavailable, nil
				}
			},
			wantOutput: []string{"Account confirmation pending"},
		},
		{
			name: "registration failure shows network error",
			deps: func(d *setupDeps) {
				d.register = func(_ context.Context, _, _ string) (*registerResult, error) {
					return nil, fmt.Errorf("dial wss://api.savecraft.gg/ws/register: connection refused")
				}
			},
			wantErr: "registration failed",
		},
		{
			name: "autostart failure returns error",
			deps: func(d *setupDeps) {
				d.installService = func() error {
					return fmt.Errorf("access denied: run as administrator")
				}
			},
			wantErr: "register autostart",
		},
		{
			name: "start daemon failure returns error",
			deps: func(d *setupDeps) {
				d.startDaemon = func(context.Context, *registerResult, string) error {
					return fmt.Errorf("binary not found")
				}
			},
			wantErr: "start daemon",
		},
		{
			name: "credential save failure returns error",
			deps: func(d *setupDeps) {
				d.writeEnv = func(_ string, _ map[string]string) error {
					return fmt.Errorf("permission denied")
				}
			},
			wantErr: "save credentials",
		},
		{
			name: "tray failure is actionable",
			cfg: func(c *setupConfig) {
				c.trayPath = "/fake/tray"
			},
			deps: func(d *setupDeps) {
				d.startTray = func(_ string, _ ...string) error {
					return fmt.Errorf("tray binary corrupt")
				}
			},
			wantErr: "Could not start tray",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			cfg := newTestSetupConfig(t, &buf)
			deps := newWorkingSetupDeps()

			if tt.cfg != nil {
				tt.cfg(&cfg)
			}
			if tt.deps != nil {
				tt.deps(&deps)
			}

			err := runSetup(context.Background(), cfg, deps)
			if strings.Contains(buf.String(), "654321") {
				t.Errorf("printed obsolete registration offer: %s", buf.String())
			}

			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error %q does not contain %q", err.Error(), tt.wantErr)
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			output := buf.String()
			for _, want := range tt.wantOutput {
				if !strings.Contains(output, want) {
					t.Errorf("output missing %q\n\nfull output:\n%s", want, output)
				}
			}
		})
	}
}

func TestSetupValidCredentialsSkipsRegistration(t *testing.T) {
	var buf bytes.Buffer
	cfg := newTestSetupConfig(t, &buf)
	cfg.authToken = "sct_valid"

	deps := newWorkingSetupDeps()
	deps.link = func(_ context.Context) (*localapi.LinkResponse, int, error) {
		return &localapi.LinkResponse{Error: "source was already registered"}, http.StatusNotFound, nil
	}

	registerCalled := false
	deps.register = func(_ context.Context, _, _ string) (*registerResult, error) {
		registerCalled = true
		return nil, fmt.Errorf("should not be called")
	}

	writeEnvCalled := false
	deps.writeEnv = func(_ string, _ map[string]string) error {
		writeEnvCalled = true
		return nil
	}

	if err := runSetup(context.Background(), cfg, deps); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if registerCalled {
		t.Error("register should not be called when credentials are valid")
	}

	if writeEnvCalled {
		t.Error("writeEnv should not be called when credentials are valid")
	}
}

func TestSetupContextCancellation(t *testing.T) {
	var buf bytes.Buffer
	cfg := newTestSetupConfig(t, &buf)

	deps := newWorkingSetupDeps()
	deps.boot = func(_ context.Context) (*localapi.BootResponse, error) {
		return nil, fmt.Errorf("connection refused")
	}
	deps.link = func(_ context.Context) (*localapi.LinkResponse, int, error) {
		return nil, 0, fmt.Errorf("connection refused")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-cancel

	err := runSetup(ctx, cfg, deps)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("missing caller cancellation: %v", err)
	}
	if !strings.Contains(err.Error(), "Setup stopped") {
		t.Fatalf("error %q does not contain %q", err.Error(), "Setup stopped")
	}
}
