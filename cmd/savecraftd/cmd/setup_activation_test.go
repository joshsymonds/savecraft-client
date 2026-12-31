package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

func TestSetupStaleVerificationCannotActivate(t *testing.T) {
	for _, verification := range []error{nil, context.DeadlineExceeded} {
		cfg := newTestSetupConfig(t, new(bytes.Buffer))
		cfg.authToken = "old"
		cfg.profileLocked = true
		lock, err := lockSetup(cfg.envPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lock.Close() })
		write := func(id string) {
			if err := envfile.Write(
				cfg.envPath,
				map[string]string{envAuthToken: cfg.authToken, envGeneration: id},
			); err != nil {
				t.Fatal(err)
			}
		}
		write("first")
		deps := newWorkingSetupDeps()
		deps.verifyToken = func(context.Context, string, string) error {
			write("second")
			return verification
		}
		deps.startDaemon = func(context.Context, *registerResult, string) error {
			t.Error("stale setup reached activation")
			return nil
		}
		if err := runSetup(t.Context(), cfg, deps); err == nil {
			t.Fatal("accepted a superseded registration")
		}
	}
}

func TestActivationDoesNotStopStartingReplacement(t *testing.T) {
	for _, state := range []localapi.State{localapi.StateStarting, localapi.StateRegistering} {
		t.Run(string(state), func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/boot" {
					t.Error("retired daemon before it identified its registration")
				}
				fmt.Fprintf(w, `{"state":%q}`, state)
			}))
			defer api.Close()
			stopped, err := shutdownStaleDaemon(t.Context(), localapi.NewClient(api.URL), "current")
			if stopped || !errors.Is(err, errIdentifying) {
				t.Fatalf("expected to wait for identity, stopped=%t err=%v", stopped, err)
			}
		})
	}
}

func TestSupervisorReplacesDaemonBetweenMutexSamples(t *testing.T) {
	var stops, probes atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/boot":
			switch probes.Add(1) {
			case 1:
				fmt.Fprint(w, `{"state":"starting"}`)
			case 3:
				if stops.Load() != 1 {
					t.Error("replacement started before stale registration was stopped")
				}
				fmt.Fprint(w, `{"state":"starting"}`)
			case 2:
				fmt.Fprint(w, `{"state":"running","registrationId":"previous"}`)
			default:
				fmt.Fprint(w, `{"state":"running","registrationId":"current"}`)
			}
		case "/shutdown":
			if probes.Load() != 2 || stops.Add(1) != 1 {
				t.Error("shutdown must target the identified previous registration exactly once")
				http.Error(w, "wrong generation", http.StatusConflict)
				return
			}
			fmt.Fprint(w, `{"ok":true}`)
		}
	}))
	defer api.Close()
	present := func() (bool, error) { return true, nil }
	active, err := awaitActivation(t.Context(), localapi.NewClient(api.URL), "current", present)
	if err != nil || !active || stops.Load() != 1 || probes.Load() != 4 {
		t.Fatalf("active %v, stops %d, probes %d, error %v", active, stops.Load(), probes.Load(), err)
	}
}

func TestWindowsLoginReloadsReplacedRegistration(t *testing.T) {
	path := newTestSetupConfig(t, new(bytes.Buffer)).envPath
	current := map[string]string{
		envGeneration: "current",
		envAuthToken:  "new-token",
		envUUID:       "new-source",
		envServerURL:  "https://current.invalid",
	}
	for key := range current {
		t.Setenv(key, "previous")
	}
	if err := envfile.Write(path, current); err != nil {
		t.Fatal(err)
	}
	if err := loadDaemonEnvironment(path, true); err != nil {
		t.Fatal(err)
	}
	for key, value := range current {
		if os.Getenv(key) != value {
			t.Errorf("stale %s", key)
		}
	}
}

func TestWindowsSetupExcludesRegistrationThroughReadiness(t *testing.T) {
	cfg := newTestSetupConfig(t, new(bytes.Buffer))
	cfg.profileLocked = true
	command := &cobra.Command{}
	check := func() {
		if err := command.RunE(command, nil); err == nil || !strings.Contains(err.Error(), "retry setup") {
			t.Fatal("another setup acquired profile")
		}
	}
	deps := newWorkingSetupDeps()
	register := deps.register
	deps.register = func(ctx context.Context, origin, host string) (*registerResult, error) {
		check()
		return register(ctx, origin, host)
	}
	deps.writeEnv = envfile.Write
	deps.boot = func(context.Context) (*localapi.BootResponse, error) {
		check()
		saved, err := envfile.Read(cfg.envPath)
		if err != nil || saved[envGeneration] == "" {
			t.Fatal("registration not published")
		}
		return &localapi.BootResponse{Generation: saved[envGeneration], State: localapi.StateRunning, Linked: true}, nil
	}
	calls := 0
	command.RunE = func(*cobra.Command, []string) error {
		calls++
		if calls != 1 {
			t.Fatal("overlap reached setup")
		}
		return runSetup(t.Context(), cfg, deps)
	}
	serializeSetup(command, cfg.envPath)
	if err := command.RunE(command, nil); err != nil {
		t.Fatal(err)
	}
}

func TestLoginRegistrationExcludesSetupAndPublishesGeneration(t *testing.T) {
	t.Setenv(envGeneration, "inherited")
	path := newTestSetupConfig(t, new(bytes.Buffer)).envPath
	cfg := &appConfig{ServerURL: "https://fixture.invalid"}
	calls := 0
	register := func(context.Context, string, string) (*registerResult, error) {
		calls++
		if other, err := lockSetup(path); err == nil {
			other.Close()
			t.Fatal("setup entered during login registration")
		}
		return &registerResult{Token: "fresh", SourceUUID: "fixture"}, nil
	}
	lock, err := lockSetup(path)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = registerOnLogin(t.Context(), cfg, path, true, register)
	_ = lock.Close()
	if err == nil || calls != 0 {
		t.Fatal("login registered during setup")
	}
	_, created, err := registerOnLogin(t.Context(), cfg, path, true, register)
	if err != nil || !created || calls != 1 {
		t.Fatalf("registration failed: %v", err)
	}
	saved, err := envfile.Read(path)
	generation := saved[envGeneration]
	if err != nil || generation == "" || generation == "inherited" || generation != os.Getenv(envGeneration) ||
		saved[envAuthToken] != cfg.AuthToken {
		t.Fatal("login did not report its persisted identity")
	}
	if _, _, err := registerOnLogin(t.Context(), &appConfig{}, path, true, register); err == nil || calls != 1 {
		t.Fatal("stale login registered over existing credentials")
	}
}

func TestNonWindowsLoginKeepsPublicationOnlyLock(t *testing.T) {
	path := newTestSetupConfig(t, new(bytes.Buffer)).envPath
	cfg := &appConfig{ServerURL: "https://fixture.invalid"}
	register := func(context.Context, string, string) (*registerResult, error) {
		lock, err := envfile.LockRegistration(path)
		if err != nil {
			t.Fatal("unexpected lock during registration", err)
		}
		_ = lock.Close()
		return &registerResult{Token: "fresh", SourceUUID: "fixture"}, nil
	}
	_, created, err := registerOnLogin(t.Context(), cfg, path, false, register)
	if err != nil || !created {
		t.Fatalf("registration failed: %v", err)
	}
	saved, err := envfile.Read(path)
	if err != nil || saved[envGeneration] != "" || saved[envAuthToken] != cfg.AuthToken {
		t.Fatal("unexpected change to non-Windows registration")
	}
}
