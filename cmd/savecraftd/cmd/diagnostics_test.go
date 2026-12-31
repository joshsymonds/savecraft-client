package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/localapi"
	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

func TestDiagnosticsSetup(t *testing.T) {
	var out bytes.Buffer
	cfg := newTestSetupConfig(t, &out)
	cfg.authToken = "sct_CANARY"
	cfg.trayPath = "/home/CANARY/tray"
	deps := newWorkingSetupDeps()
	deps.verifyToken = func(context.Context, string, string) error {
		return fmt.Errorf("verify: %w", fmt.Errorf("Bearer sct_CANARY"))
	}
	deps.startTray = func(string, ...string) error { return fmt.Errorf("start /home/CANARY/tray") }
	if err := runSetup(t.Context(), cfg, deps); err == nil || strings.Contains(out.String(), "CANARY") {
		t.Fatal("tray launch failure hidden or leaked")
	}
	out.Reset()
	deps.startTray = newWorkingSetupDeps().startTray
	if err := runSetup(t.Context(), cfg, deps); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "CANARY") {
		t.Error("setup printed nested errors")
	}
	if !strings.Contains(out.String(), "Link code: 123456") || !strings.Contains(out.String(), "/link/123456") {
		t.Error("missing intentional pairing output")
	}
}

func TestDiagnosticsCommand(t *testing.T) {
	var profileOverride atomic.Pointer[string]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/logs" {
			t.Errorf("unexpected endpoint %s", r.URL.Path)
		}
		const header = "X-Savecraft-Profile"
		if runtime.GOOS == "windows" && r.Header.Get(header) == "" {
			t.Error("missing diagnostics profile")
		}
		profile := r.Header.Get(header)
		if override := profileOverride.Load(); override != nil {
			profile = *override
		}
		if profile != "" {
			w.Header().Set(header, profile)
		}
		fmt.Fprint(
			w,
			`{"entries":[{"level":"ERROR","msg":"failed to read save file","attrs":{"error":"CANARY","version":"1.2.3"}}]}`,
		)
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	diagnosticHome(t)
	t.Setenv("SAVECRAFT_STATUS_PORT", "")
	if err := envfile.Write(
		envfile.EnvFilePath("savecraft-test"),
		map[string]string{"SAVECRAFT_STATUS_PORT": port},
	); err != nil {
		t.Fatal(err)
	}
	cmd := buildDiagnosticsCommand("savecraft-test", "0")
	cmd.SetArgs([]string{})
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "CANARY") || !strings.Contains(out.String(), "read permissions") {
		t.Error("unsafe or unhelpful CLI preview")
	}
	if runtime.GOOS == "windows" {
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		for _, response := range []string{"other-profile", ""} {
			profileOverride.Store(&response)
			out.Reset()
			if err := cmd.Execute(); err == nil || out.Len() != 0 {
				t.Fatalf("preview with unverified profile %q: %q, %v", response, out.String(), err)
			}
		}
		profileOverride.Store(nil)
	}
	t.Setenv("SAVECRAFT_STATUS_PORT", "invalid")
	if err := cmd.Execute(); err == nil {
		t.Error("process override ignored")
	}
}

func TestDiagnosticsProcessStderr(t *testing.T) {
	if os.Getenv("SAVECRAFT_TEST_DIAGNOSTIC_CHILD") == "1" {
		os.Args = []string{"savecraftd", "run"} //nolint:reassign // Replace test flags only in this child process.
		if err := Execute(
			"1.2.3",
			"https://example.invalid",
			"https://example.invalid",
			"savecraft-test",
			"0",
			"https://example.invalid",
		); err == nil {
			t.Fatal("expected invalid configuration")
		}
		return
	}
	home := t.TempDir()
	proc := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDiagnosticsProcessStderr$")
	proc.Env = append(
		os.Environ(),
		"HOME="+home,
		"XDG_CONFIG_HOME="+home,
		"USERPROFILE="+home,
		"APPDATA="+home,
		"LOCALAPPDATA="+home,
		"SAVECRAFT_TEST_DIAGNOSTIC_CHILD=1",
		"SAVECRAFT_STATUS_PORT=0",
		"SAVECRAFT_SERVER_URL=invalid://CANARY:761284@example.invalid",
		"SAVECRAFT_AUTH_TOKEN=sct_CANARY",
	)
	var stderr bytes.Buffer
	proc.Stderr = &stderr
	if err := proc.Run(); err != nil {
		t.Fatal(err)
	}
	got := stderr.String()
	if strings.Contains(got, "CANARY") || strings.Contains(got, "761284") ||
		!strings.Contains(got, "configuration failed") ||
		!strings.Contains(got, "1.2.3") {
		t.Errorf("unsafe or incomplete stderr: %q", got)
	}
}

func diagnosticHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME", "LOCALAPPDATA"} {
		t.Setenv(key, home)
	}
}

func TestDiagnosticsSetupCommand(t *testing.T) {
	diagnosticHome(t)
	t.Setenv(envAuthToken, "")
	for _, stage := range []string{"pair", "registration", "save credentials"} {
		t.Run(stage, func(t *testing.T) {
			deps := newWorkingSetupDeps()
			cause := fmt.Errorf("nested: %w", fmt.Errorf("sct_CANARY"))
			switch stage {
			case "registration":
				deps.register = func(context.Context, string, string) (*registerResult, error) { return nil, cause }
			case "save credentials":
				deps.writeEnv = func(string, map[string]string) error { return cause }
			}
			cmd := buildSetupWithDeps(
				"https://example.invalid",
				"savecraft-test",
				"9182",
				"1.2.3",
				func(string, *localapi.Client) setupDeps { return deps },
			)
			cmd.SetArgs([]string{})
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true
			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			err := executeCommand(cmd, "1.2.3")
			out, diagnostic := stdout.String(), stderr.String()
			if strings.Contains(out+diagnostic, "CANARY") || strings.Contains(diagnostic, "123456") ||
				strings.Contains(diagnostic, "/link/") {
				t.Error("sensitive output on diagnostic stream")
			}
			if stage == "pair" {
				if err != nil || !strings.Contains(out, "Link code: 123456") ||
					!strings.Contains(out, "https://savecraft.gg/link/123456") {
					t.Error("missing intentional stdout pairing")
				}
			} else if err == nil || !strings.Contains(diagnostic, stage) || !strings.Contains(diagnostic, "1.2.3") {
				t.Errorf("missing safe setup failure: %q", diagnostic)
			}
		})
	}
}

type cleanupError struct{ calls int }

func (e *cleanupError) Error() string {
	e.calls++
	return "remove /home/CANARY: sct_CANARY"
}

func TestDiagnosticsUninstall(t *testing.T) {
	diagnosticHome(t)
	for _, fatal := range []bool{false, true} {
		var cause cleanupError
		var stdout, stderr bytes.Buffer
		remove := func(_ context.Context, _ svcmgr.Config, out io.Writer, _ func(map[string]string)) error {
			if fatal {
				return errors.Join(&cause)
			}
			fmt.Fprintln(out, "Warning: service cleanup failed. Check service permissions.")
			return nil
		}
		cmd := buildUninstallWithRemover(svcmgr.Config{}, remove)
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs([]string{})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		err := executeCommand(cmd, "1.2.3")
		if (err != nil) != fatal || cause.calls != 0 || strings.Contains(stdout.String()+stderr.String(), "CANARY") {
			t.Errorf("unexpected cleanup result or error formatting, fatal=%v calls=%d", fatal, cause.calls)
		}
		if strings.Contains(stdout.String(), "All Savecraft files") {
			t.Error("claimed complete removal despite cleanup failure")
		}
		if fatal {
			if !strings.Contains(stderr.String(), "permissions") || !strings.Contains(stderr.String(), "1.2.3") {
				t.Errorf("missing cleanup advice: %q", stderr.String())
			}
		} else if !strings.Contains(stdout.String(), "service cleanup failed") {
			t.Error("lost service warning")
		}
	}
}

func TestDiagnosticsRejectsInvalidProfilePort(t *testing.T) {
	diagnosticHome(t)
	const app = "diagnostics-test"
	if err := os.MkdirAll(envfile.EnvFilePath(app), 0700); err != nil {
		t.Fatal(err)
	}
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("read diagnostics from fallback despite unreadable profile")
		w.Header().Set("X-Savecraft-Profile", r.Header.Get("X-Savecraft-Profile"))
		fmt.Fprint(w, `{"entries":[]}`)
	}))
	defer fallback.Close()
	_, port, err := net.SplitHostPort(fallback.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	for _, override := range []string{"", "0"} {
		t.Setenv("SAVECRAFT_STATUS_PORT", override)
		cmd := buildDiagnosticsCommand(app, port)
		cmd.SetArgs([]string{})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		var output, diagnostic bytes.Buffer
		cmd.SetOut(&output)
		cmd.SetErr(&diagnostic)
		if err := executeCommand(cmd, "1.2.3"); err == nil || output.Len() != 0 ||
			!strings.Contains(diagnostic.String(), "SAVECRAFT_STATUS_PORT") ||
			strings.Contains(diagnostic.String(), envfile.EnvFilePath(app)) {
			t.Errorf(
				"override %q: output %q, diagnostics %q, error %v",
				override,
				output.String(),
				diagnostic.String(),
				err,
			)
		}
	}
}
