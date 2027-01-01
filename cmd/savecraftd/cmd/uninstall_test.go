package cmd

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/svcmgr"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

func TestUninstallCacheOverride(t *testing.T) {
	if runtime.GOOS != osLinux {
		t.Skip("XDG paths")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "my data"))
	for _, override := range []string{filepath.Join(home, "shared", "plugins"), home, "/", "relative"} {
		t.Setenv("SAVECRAFT_CACHE_DIR", override)
		paths, err := svcmgr.ResolveUninstallPaths("savecraft")
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(home, "my data", "savecraft"); paths.DataDir != want {
			t.Errorf("override %q selected %q, want %q", override, paths.DataDir, want)
		}
	}
}

func TestUninstallDeregisterConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		code      websocket.StatusCode
		reason    string
		confirmed bool
	}{
		{"ack", 1000, "source removed", true}, {"unrelated close", 1000, "", false}, {"failure", 1011, "failure", false}, {"lost connection", 0, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer c.CloseNow()
				for i := range 2 {
					kind, data, err := c.Read(r.Context())
					var msg pb.Message
					if err != nil || kind != websocket.MessageBinary || proto.Unmarshal(data, &msg) != nil ||
						(i == 0 && msg.GetSourceOnline() == nil) || (i == 1 && msg.GetDeregisterSource() == nil) {
						t.Errorf("unexpected request frame %d: %T, %v", i, msg.Payload, err)
						return
					}
				}
				ordinary, err := proto.Marshal(
					&pb.Message{Payload: &pb.Message_ConfigUpdate{ConfigUpdate: &pb.ConfigUpdate{}}},
				)
				if err != nil {
					t.Error(err)
					return
				}
				if err := c.Write(r.Context(), websocket.MessageBinary, ordinary); err != nil {
					t.Error(err)
					return
				}
				if tc.code != 0 {
					_ = c.Close(tc.code, tc.reason)
				}
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if err := wsDeregister(ctx, srv.URL, "fixture"); (err == nil) != tc.confirmed {
				t.Errorf("confirmed=%v, want %v", err == nil, tc.confirmed)
			}
		})
	}
}

func TestUninstallOffline(t *testing.T) {
	t.Setenv("SAVECRAFT_DEV", "1")
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	vars := map[string]string{envAuthToken: "fixture-secret", envServerURL: server.URL}
	for _, message := range []string{"remote removal unconfirmed", "Remote deregistration skipped"} {
		cmd := buildUninstallWithRemover(svcmgr.Config{}, func(
			_ context.Context, _ svcmgr.Config, _ io.Writer, deregister func(map[string]string),
		) error {
			deregister(vars)
			vars = nil
			return nil
		})
		var out strings.Builder
		cmd.SetOut(&out)
		cmd.SetArgs([]string{})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), message) ||
			!strings.Contains(out.String(), "Removed verified local files") ||
			strings.Contains(out.String(), "fixture-secret") {
			t.Errorf("unexpected status: %s", out.String())
		}
	}
}

func TestUninstallDiagnostics(t *testing.T) {
	if runtime.GOOS != osLinux {
		t.Skip("XDG paths")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	config := filepath.Join(home, "CANARY")
	t.Setenv("XDG_CONFIG_HOME", config)
	if err := os.WriteFile(config, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := buildUninstallCommand(svcmgr.Config{Name: "savecraft-daemon", AppName: "savecraft"})
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs([]string{})
	if err := executeCommand(cmd, "1.0.0"); err == nil || strings.Contains(out.String(), "CANARY") ||
		!strings.Contains(out.String(), "removal incomplete") {
		t.Fatalf("missing or unsafe cleanup diagnostic: %s", out.String())
	}
}

func TestUninstallUnmarkedMSI(t *testing.T) {
	var cause cleanupError
	cmd := buildUninstallWithRemover(svcmgr.Config{}, func(
		_ context.Context, _ svcmgr.Config, _ io.Writer, _ func(map[string]string),
	) error {
		return errors.Join(&cause, svcmgr.ErrMSIUpgradeRequired)
	})
	var stdout, stderr strings.Builder
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := executeCommand(cmd, "1.2.3")
	if !errors.Is(err, svcmgr.ErrMSIUpgradeRequired) || stdout.Len() != 0 || cause.calls != 0 ||
		!strings.Contains(stderr.String(), "Automatic removal stopped") ||
		strings.Contains(stderr.String(), "support") ||
		!strings.Contains(stderr.String(), "latest signed Savecraft installer") ||
		!strings.Contains(stderr.String(), "Do not uninstall") || strings.Contains(stderr.String(), "Please upgrade") {
		t.Fatalf("expected only safe migration guidance, got %s, %s", stdout.String(), stderr.String())
	}
}

func TestUninstallServiceAdvice(t *testing.T) {
	cfg := svcmgr.Config{Name: "savecraft-daemon", AppName: "savecraft"}
	cmd := buildUninstallCommand(cfg)
	flag := cmd.Flags().Lookup("no-service")
	if runtime.GOOS != osLinux {
		if flag != nil {
			t.Fatal("Linux option exposed on another platform")
		}
		return
	}
	if flag == nil || flag.DefValue != "false" || !strings.Contains(flag.Usage, "manual") {
		t.Fatal("missing explicit manual installation option")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", home)
	// Simulate an unreachable manager even on hosts without systemd.
	if err := os.WriteFile(filepath.Join(home, "systemctl"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME"} {
		t.Setenv(key, "")
	}
	dir := filepath.Join(home, ".config", cfg.AppName)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "env")
	const data = "SAVECRAFT_AUTH_TOKEN=fixture\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{}, {"--no-service"}} {
		cmd = buildUninstallCommand(cfg)
		var out strings.Builder
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs(args)
		err := executeCommand(cmd, "1.0.0")
		if !errors.Is(err, svcmgr.ErrUnverifiedService) || !strings.Contains(out.String(), "original login and XDG") ||
			strings.Contains(out.String(), "Remote deregistration") || strings.Contains(out.String(), "fixture") {
			t.Fatalf("wrong failure for %v: %s", args, out.String())
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != data {
			t.Fatal("changed profile")
		}
	}
}
