package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

func TestTrayLegacyDaemon(t *testing.T) {
	id, err := localapi.ProfileID(appName)
	if err != nil {
		t.Fatal(err)
	}
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("X-Savecraft-Profile") != id {
			t.Error("unexpected tray request")
		}
		// A pre-profile daemon ignores the request header and sends no echo.
		switch r.URL.Path {
		case "/boot":
			fmt.Fprint(w, `{"state":"registered"}`)
		case "/link":
			fmt.Fprintf(w, `{"linkCode":"ABC","linkUrl":"https://example.invalid/link/ABC","expiresAt":%q}`,
				time.Now().Add(time.Hour).Format(time.RFC3339))
		case "/logs":
			fmt.Fprint(w, `{"entries":[{"level":"ERROR","msg":"plugin parse failed",
				"attrs":{"version":"1.2.3","error":{"cause":"CANARY"}}}]}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer daemon.Close()
	_, port, err := net.SplitHostPort(daemon.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SAVECRAFT_STATUS_PORT", port)
	client, _, err := trayClient()
	if err != nil {
		t.Fatal(err)
	}
	app := newTrayApp(client, io.Discard)
	app.logger.Info("starting tray")
	boot, err := readBoot(t.Context(), client)
	if err != nil || !boot.ready() || boot.confirmed() {
		t.Fatalf("legacy boot: %+v %v", boot, err)
	}
	if link := app.currentLink(t.Context()); link == nil || link.LinkCode != "ABC" {
		t.Fatalf("legacy link: %+v", link)
	}
	var preview, copied string
	err = app.reviewDiagnostics(t.Context(), func(text string) (bool, error) {
		preview = text
		return true, nil
	}, func(text string) error {
		copied = text
		return nil
	})
	if err != nil || copied != preview || strings.Contains(preview, "CANARY") ||
		strings.Contains(preview, "unavailable") {
		t.Fatalf("unsafe or incomplete legacy diagnostics: %q %q %v", preview, copied, err)
	}
	for _, want := range []string{"Tray events", "ERROR plugin parse failed", "version=1.2.3", "recovery="} {
		if !strings.Contains(preview, want) {
			t.Errorf("preview missing %q: %q", want, preview)
		}
	}
}
