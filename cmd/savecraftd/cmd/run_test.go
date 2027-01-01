package cmd

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/localapi"
	"github.com/joshsymonds/savecraft-client/internal/selfupdate/handoff"
)

func TestLoadConfig_UsesServerURLDefault(t *testing.T) {
	// Unset SAVECRAFT_SERVER_URL so loadConfig falls back to default.
	t.Setenv(envServerURL, "")
	os.Unsetenv(envServerURL)

	t.Setenv(envAuthToken, "test-token")

	cfg, err := loadConfig("https://staging-api.savecraft.gg", "https://staging-install.savecraft.gg", "1.2.3-test")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if cfg.ServerURL != "https://staging-api.savecraft.gg" {
		t.Errorf("ServerURL = %q, want https://staging-api.savecraft.gg", cfg.ServerURL)
	}
	if cfg.InstallURL != "https://staging-install.savecraft.gg" {
		t.Errorf("InstallURL = %q, want https://staging-install.savecraft.gg", cfg.InstallURL)
	}
	// The daemon must report the build-time (ldflag) version: it is the
	// anchor Check compares against the manifest, and the version the server
	// sees in sourceOnline. An env-derived value here caused every production
	// daemon to report "dev" and loop detect→anti-rollback-refuse every 6h.
	if cfg.Daemon.Version != "1.2.3-test" {
		t.Errorf("Daemon.Version = %q, want the ldflag version 1.2.3-test", cfg.Daemon.Version)
	}
}

func TestLoadConfig_EnvVarOverridesDefault(t *testing.T) {
	t.Setenv(envServerURL, "https://custom.savecraft.gg")
	t.Setenv("SAVECRAFT_INSTALL_URL", "https://custom-install.savecraft.gg")
	t.Setenv(envAuthToken, "test-token")

	cfg, err := loadConfig("https://staging-api.savecraft.gg", "https://staging-install.savecraft.gg", "1.2.3-test")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if cfg.ServerURL != "https://custom.savecraft.gg" {
		t.Errorf("ServerURL = %q, want https://custom.savecraft.gg", cfg.ServerURL)
	}
	if cfg.InstallURL != "https://custom-install.savecraft.gg" {
		t.Errorf("InstallURL = %q, want https://custom-install.savecraft.gg", cfg.InstallURL)
	}
}

func TestLoadConfig_EnvFileOverridesDefault(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "env")

	if err := envfile.Write(envPath, map[string]string{
		envServerURL:            "https://from-file.savecraft.gg",
		"SAVECRAFT_INSTALL_URL": "https://install-from-file.savecraft.gg",
		envAuthToken:            "file-token",
	}); err != nil {
		t.Fatalf("write env file: %v", err)
	}

	// Ensure env vars are unset so env file takes effect.
	t.Setenv(envServerURL, "")
	os.Unsetenv(envServerURL)
	t.Setenv("SAVECRAFT_INSTALL_URL", "")
	os.Unsetenv("SAVECRAFT_INSTALL_URL")
	t.Setenv(envAuthToken, "")
	os.Unsetenv(envAuthToken)

	loadEnvFileDefaultsFromPath(envPath)

	cfg, err := loadConfig("https://staging-api.savecraft.gg", "https://staging-install.savecraft.gg", "1.2.3-test")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if cfg.ServerURL != "https://from-file.savecraft.gg" {
		t.Errorf("ServerURL = %q, want https://from-file.savecraft.gg", cfg.ServerURL)
	}
	if cfg.InstallURL != "https://install-from-file.savecraft.gg" {
		t.Errorf("InstallURL = %q, want https://install-from-file.savecraft.gg", cfg.InstallURL)
	}
}

func TestLoadConfig_FailsWithNoServerURL(t *testing.T) {
	t.Setenv(envServerURL, "")
	os.Unsetenv(envServerURL)
	t.Setenv(envAuthToken, "test-token")

	_, err := loadConfig("", "https://install.savecraft.gg", "1.2.3-test")
	if err == nil {
		t.Fatal("expected error when no server URL available, got nil")
	}
}

func TestLoadConfig_FailsWithNoInstallURL(t *testing.T) {
	t.Setenv(envServerURL, "https://api.savecraft.gg")
	t.Setenv(envAuthToken, "test-token")
	t.Setenv("SAVECRAFT_INSTALL_URL", "")
	os.Unsetenv("SAVECRAFT_INSTALL_URL")

	_, err := loadConfig("https://api.savecraft.gg", "", "1.2.3-test")
	if err == nil {
		t.Fatal("expected error when no install URL available, got nil")
	}
}

func TestLoadConfig_InstallURLFallsBackToDefault(t *testing.T) {
	t.Setenv(envServerURL, "https://api.savecraft.gg")
	t.Setenv(envAuthToken, "test-token")
	t.Setenv("SAVECRAFT_INSTALL_URL", "")
	os.Unsetenv("SAVECRAFT_INSTALL_URL")

	cfg, err := loadConfig("", "https://install.savecraft.gg", "1.2.3-test")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if cfg.InstallURL != "https://install.savecraft.gg" {
		t.Errorf("InstallURL = %q, want https://install.savecraft.gg", cfg.InstallURL)
	}
}

func TestLoadConfig_AcceptsMissingAuthToken(t *testing.T) {
	t.Setenv(envServerURL, "https://api.savecraft.gg")
	t.Setenv(envAuthToken, "")
	os.Unsetenv(envAuthToken)

	cfg, err := loadConfig("https://api.savecraft.gg", "https://install.savecraft.gg", "1.2.3-test")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if cfg.AuthToken != "" {
		t.Errorf("AuthToken = %q, want empty string", cfg.AuthToken)
	}
}

func TestAutoRegister_SkipsIfTokenExists(t *testing.T) {
	cfg := &appConfig{
		ServerURL: "https://api.savecraft.gg",
		AuthToken: "dvt_existing",
		Daemon:    daemonConfigDefaults("test-host", "dev"),
	}
	cfg.Daemon.AuthToken = "dvt_existing"

	result, registered, err := autoRegister(context.Background(), cfg, "/nonexistent/path")
	if err != nil {
		t.Fatalf("autoRegister: %v", err)
	}

	if registered {
		t.Error("expected registered=false when token exists")
	}
	if result != nil {
		t.Error("expected nil result when token exists")
	}
}

// -- Server/install URL scheme pinning (finding 4.2 / epic R7) ---------------

func TestRequireSecureURL(t *testing.T) {
	tests := []struct {
		name    string
		rawURL  string
		dev     bool
		wantErr bool
	}{
		{"https ok", "https://api.savecraft.gg", false, false},
		{"wss ok", "wss://api.savecraft.gg/ws", false, false},
		{"http rejected no dev", "http://api.savecraft.gg", false, true},
		{"http remote rejected even in dev", "http://evil.com", true, true},
		{"ws remote rejected even in dev", "ws://10.0.0.5:8787", true, true},
		{"http loopback ok in dev", "http://localhost:8787", true, false},
		{"http 127.0.0.1 ok in dev", "http://127.0.0.1:8787", true, false},
		{"http ::1 ok in dev", "http://[::1]:8787", true, false},
		{"http loopback rejected without dev", "http://localhost:8787", false, true},
		{"look-alike host rejected", "http://localhost.evil.com", true, true},
		{"empty rejected", "", false, true},
		{"garbage rejected", "://nonsense", false, true},
		{"no host rejected", "https://", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := requireSecureURL(tt.rawURL, tt.dev)
			if tt.wantErr && err == nil {
				t.Errorf("requireSecureURL(%q, dev=%v) = nil, want error", tt.rawURL, tt.dev)
			}
			if !tt.wantErr && err != nil {
				t.Errorf("requireSecureURL(%q, dev=%v) = %v, want nil", tt.rawURL, tt.dev, err)
			}
		})
	}
}

func TestLoadConfig_RejectsPlaintextServerURL(t *testing.T) {
	t.Setenv(envServerURL, "http://api.savecraft.gg")
	t.Setenv(envAuthToken, "test-token")
	t.Setenv("SAVECRAFT_DEV", "")
	os.Unsetenv("SAVECRAFT_DEV")

	_, err := loadConfig("https://api.savecraft.gg", "https://install.savecraft.gg", "1.2.3-test")
	if err == nil {
		t.Fatal("expected loadConfig to reject a plaintext server URL")
	}
}

func TestLoadConfig_RejectsPlaintextInstallURL(t *testing.T) {
	t.Setenv(envServerURL, "https://api.savecraft.gg")
	t.Setenv("SAVECRAFT_INSTALL_URL", "http://install.savecraft.gg")
	t.Setenv(envAuthToken, "test-token")
	t.Setenv("SAVECRAFT_DEV", "")
	os.Unsetenv("SAVECRAFT_DEV")

	_, err := loadConfig("https://api.savecraft.gg", "https://install.savecraft.gg", "1.2.3-test")
	if err == nil {
		t.Fatal("expected loadConfig to reject a plaintext install URL")
	}
}

func TestLoadConfig_AllowsLoopbackPlaintextInDevMode(t *testing.T) {
	t.Setenv(envServerURL, "http://localhost:8787")
	t.Setenv("SAVECRAFT_INSTALL_URL", "http://127.0.0.1:8788")
	t.Setenv(envAuthToken, "test-token")
	t.Setenv("SAVECRAFT_DEV", "1")

	cfg, err := loadConfig("https://api.savecraft.gg", "https://install.savecraft.gg", "1.2.3-test")
	if err != nil {
		t.Fatalf("loadConfig with dev loopback: %v", err)
	}
	if cfg.ServerURL != "http://localhost:8787" {
		t.Errorf("ServerURL = %q", cfg.ServerURL)
	}
}

const handoffFixtureApp = "savecraft-fixture"

func TestComponentDaemonChild(t *testing.T) {
	if os.Getenv("SAVECRAFT_TEST_CHILD") != "1" {
		return
	}
	run := buildRunFunc("2", "", "", handoffFixtureApp, "", "")
	if err := run(nil, nil); err != nil {
		t.Fatal(err)
	}
	// This subprocess used stdout as the handoff pipe. The parent owns
	// test reporting, including coverage output after the pipe closes.
	os.Exit(0)
}

func TestComponentRealDaemonHandoff(t *testing.T) {
	home := t.TempDir()
	remote := httptest.NewServer(http.NotFoundHandler())
	defer remote.Close()
	listener, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestComponentDaemonChild$")
	cmd.Stderr = os.Stderr
	cmd.Env = []string{
		"GORACE=" + os.Getenv("GORACE") + " atexit_sleep_ms=0",
		"HOME=" + home, "USERPROFILE=" + home, "APPDATA=" + home, "LOCALAPPDATA=" + home,
		"XDG_DATA_HOME=" + home, "XDG_CONFIG_HOME=" + home, "XDG_CACHE_HOME=" + home,
		"SystemRoot=" + os.Getenv("SystemRoot"), "SAVECRAFT_TEST_CHILD=1", "SAVECRAFT_RETRY_TRAY=2", "SAVECRAFT_DEV=1",
		"SAVECRAFT_AUTH_TOKEN=fixture", "SAVECRAFT_SOURCE_ID=fixture", "SAVECRAFT_STATUS_PORT=" + port,
		"SAVECRAFT_SERVER_URL=" + remote.URL, "SAVECRAFT_INSTALL_URL=" + remote.URL,
	}
	client, err := localapi.NewProfileClient("http://localhost:"+port, handoffFixtureApp)
	if err != nil {
		t.Fatal(err)
	}
	child, err := handoff.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if err = child.Commit(func() error {
		boot, bootErr := client.Boot(ctx)
		if bootErr != nil {
			return bootErr
		}
		if boot.State != localapi.StateRegistering {
			t.Errorf("public readiness before publication: %+v", boot)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost:"+port+"/status", nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Error("healthy status before publication")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	boot, err := client.Boot(ctx)
	for err == nil && boot.State == localapi.StateRegistering {
		time.Sleep(time.Millisecond)
		boot, err = client.Boot(ctx)
	}
	if err != nil || boot.State != localapi.StateRunning || boot.PendingVersion != "2" {
		child.Abort()
		t.Fatalf("replacement boot: %+v %v", boot, err)
	}
	if err = client.Shutdown(ctx); err != nil {
		child.Abort()
		t.Fatal(err)
	}
	if err = child.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestComponentRestartDoesNotFallThrough(t *testing.T) {
	cfg := daemon.Config{Version: "1"}
	d := daemon.New(cfg, nil, nil, nil, nil, nil, nil, nil)
	plain := 0
	restart := buildRestartFunc(t.Context(), d, func() error { plain++; return nil })
	if err := restart(); err != nil || plain != 1 {
		t.Error("plain restart unavailable")
	}
	d.StorePendingUpdate(&daemon.CheckResult{Tray: &daemon.UpdateInfo{Version: "1"}})
	if err := restart(); err == nil || plain != 1 {
		t.Error("missing updater should fail without a plain restart")
	}
}
