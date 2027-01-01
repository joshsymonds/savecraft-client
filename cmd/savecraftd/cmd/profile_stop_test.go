package cmd

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/localapi"
	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

func TestStopUsesProfilePort(t *testing.T) {
	home := t.TempDir()
	for _, key := range []string{"APPDATA", "HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(key, home)
	}
	t.Setenv("SAVECRAFT_STATUS_PORT", "")
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("stop reached the default port")
	}))
	defer other.Close()

	const app = "stop-fixture"
	api := localapi.NewServer("127.0.0.1:0", nil)
	if err := api.BindProfile(app); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	api.SetShutdownFunc(func() { close(stopped) })
	if err := api.Start("fixture"); err != nil {
		t.Fatal(err)
	}
	defer api.Shutdown(t.Context())
	_, port, err := net.SplitHostPort(api.Addr())
	if err != nil {
		t.Fatal(err)
	}
	if err := envfile.Write(envfile.EnvFilePath(app), map[string]string{"SAVECRAFT_STATUS_PORT": port}); err != nil {
		t.Fatal(err)
	}
	_, fallback, err := net.SplitHostPort(other.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir()) // Force manual fallback without contacting a real user manager.
	cmd := buildStopCommand(svcmgr.Config{AppName: app, Name: app + "-daemon"}, fallback)
	cmd.SetArgs([]string{})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("selected daemon did not receive shutdown")
	}
}
