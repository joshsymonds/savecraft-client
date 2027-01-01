package cmd

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

func TestSetupTrayLaunchAdvice(t *testing.T) {
	var stdout, stderr bytes.Buffer
	cfg := newTestSetupConfig(t, &stdout)
	cfg.trayPath = filepath.Join(t.TempDir(), "savecraft-tray.exe")
	if err := os.WriteFile(cfg.trayPath, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	cause := errors.New("exec format error at CANARY")
	deps := newWorkingSetupDeps()
	deps.startTray = func(string, ...string) error { return cause }
	command := &cobra.Command{
		Use: "setup", SilenceUsage: true, SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error { return runSetup(cmd.Context(), cfg, deps) },
	}
	command.SetArgs([]string{})
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	err := executeCommand(command, "1.2.3")
	if !errors.Is(err, cause) || !strings.Contains(stderr.String(), "start tray") ||
		!strings.Contains(stderr.String(), "rerun setup") ||
		strings.Contains(stdout.String()+stderr.String(), "CANARY") {
		t.Fatalf("error %v, stdout %q, stderr %q", err, stdout.String(), stderr.String())
	}
}

func TestSetupLocalTimeoutAfterPending(t *testing.T) {
	for _, stall := range []string{"boot", "link"} {
		t.Run(stall, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var output bytes.Buffer
				cfg := newTestSetupConfig(t, &output)
				cfg.authToken = "saved"
				deps := newWorkingSetupDeps()
				deps.sleep = time.Sleep
				pending := false
				deps.boot = func(ctx context.Context) (*localapi.BootResponse, error) {
					if pending && stall == "boot" {
						<-ctx.Done()
						return nil, ctx.Err()
					}
					return &localapi.BootResponse{State: localapi.StateRunning}, nil
				}
				deps.link = func(ctx context.Context) (*localapi.LinkResponse, int, error) {
					if pending && stall == "link" {
						<-ctx.Done()
						return nil, 0, ctx.Err()
					}
					pending = true
					return &localapi.LinkResponse{State: localapi.StateRunning}, http.StatusServiceUnavailable, nil
				}
				err := runSetup(t.Context(), cfg, deps)
				if !pending || err == nil || !strings.Contains(err.Error(), "daemon not ready") ||
					strings.Contains(output.String(), "confirmation pending") {
					t.Fatalf("error %v, output %q", err, output.String())
				}
			})
		})
	}
}

func TestWindowsSetupRequiresInstalledTrayPoll(t *testing.T) {
	for _, tray := range []string{"missing", "exited", "polling"} {
		t.Run(tray, func(t *testing.T) {
			var output bytes.Buffer
			cfg := newTestSetupConfig(t, &output)
			cfg.profileLocked = true
			cfg.version = "1.2.3"
			cfg.authToken = "saved"
			cfg.trayPath = setupTrayPath(filepath.Join(t.TempDir(), "savecraftd.exe"), true)
			if err := envfile.Write(
				cfg.envPath,
				map[string]string{envAuthToken: cfg.authToken, envGeneration: "B"},
			); err != nil {
				t.Fatal(err)
			}
			deps := newWorkingSetupDeps()
			if tray == "missing" {
				deps.startTray = func(path string, _ ...string) error {
					_, err := os.Stat(path)
					return err
				}
			}
			deps.boot = func(context.Context) (*localapi.BootResponse, error) {
				return &localapi.BootResponse{
					Generation: "B",
					Version:    cfg.version,
					State:      localapi.StateRunning,
					Linked:     true,
				}, nil
			}
			deps.trayReady = func(path, port, version, generation string) bool {
				if path != cfg.trayPath || port != cfg.statusPort || version != cfg.version || generation != "B" {
					t.Fatal("checked a different tray or daemon")
				}
				return tray == "polling"
			}
			err := runSetup(t.Context(), cfg, deps)
			want := tray == "polling"
			if (err == nil) != want || strings.Contains(output.String(), "Already linked") != want ||
				(err != nil && !strings.Contains(strings.ToLower(err.Error()), "tray")) {
				t.Fatalf("error %v, output %q", err, output.String())
			}
		})
	}
}

func TestWindowsSetupMigratesLegacyRegistration(t *testing.T) {
	t.Setenv(envUUID, "source-B")
	var output bytes.Buffer
	cfg := newTestSetupConfig(t, &output)
	cfg.profileLocked = true
	cfg.authToken = "token-B"
	cfg.version = "1.2.3"
	cfg.serverURL = "https://example.invalid"
	saved := map[string]string{
		envAuthToken: cfg.authToken, envUUID: "source-B", envServerURL: cfg.serverURL, "OTHER": "untouched",
	}
	if err := envfile.Write(cfg.envPath, saved); err != nil {
		t.Fatal(err)
	}
	lock, err := lockSetup(cfg.envPath)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	deps := newWorkingSetupDeps()
	deps.writeEnv = envfile.Write
	var generation string
	deps.startDaemon = func(_ context.Context, reg *registerResult, expected string) error {
		current, readErr := envfile.Read(cfg.envPath)
		if readErr != nil || reg != nil || expected == "" || current[envGeneration] != expected {
			t.Fatal("activation did not use the persisted generation")
		}
		delete(current, envGeneration)
		if !maps.Equal(current, saved) || (generation != "" && generation != expected) {
			t.Fatal("changed registration or settings on retry")
		}
		generation = expected
		return nil
	}
	active := "source-A-generation"
	deps.boot = func(context.Context) (*localapi.BootResponse, error) {
		return &localapi.BootResponse{
			Generation: active,
			Version:    cfg.version,
			State:      localapi.StateRunning,
			Linked:     true,
		}, nil
	}
	if err := runSetup(t.Context(), cfg, deps); err == nil || strings.Contains(output.String(), "Already linked") {
		t.Fatal("accepted another source on the same build")
	}
	active = generation
	if err := runSetup(t.Context(), cfg, deps); err != nil || !strings.Contains(output.String(), "Already linked") {
		t.Fatalf("failed to reuse migrated profile: %v", err)
	}
}
