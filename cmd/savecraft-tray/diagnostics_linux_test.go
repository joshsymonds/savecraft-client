package main

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

func TestDiagnosticsClipboardCommands(t *testing.T) {
	// Resolve cat before restricting PATH to the disposable commands.
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CAPTURE_CAT", cat)
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("WAYLAND_DISPLAY", "synthetic")
	t.Setenv("CAPTURE", dir)
	for _, name := range []string{"zenity", "wl-copy"} {
		script := `#!/bin/sh
exec "$CAPTURE_CAT" > "$CAPTURE/${0##*/}.txt"
`
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(
			w,
			`{"entries":[{"level":"ERROR","msg":"plugin parse failed","attrs":{"summary":"CANARY","link_url":"https://example.invalid/link/761284","error":{"cause":"sct_CANARY"}}}]}`,
		)
	}))
	defer srv.Close()
	app := trayApp{client: localapi.NewClient(srv.URL), logger: slog.New(slog.DiscardHandler)}
	show := func(text string) (bool, error) { return previewDiagnostics(t.Context(), text) }
	if err := app.reviewDiagnostics(t.Context(), show, copyToClipboard); err != nil {
		t.Fatal(err)
	}
	preview, err := os.ReadFile(filepath.Join(dir, "zenity.txt"))
	if err != nil {
		t.Fatal(err)
	}
	copied, err := os.ReadFile(filepath.Join(dir, "wl-copy.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(preview, copied) || !bytes.Contains(copied, []byte("plugin parse failed")) ||
		bytes.Contains(copied, []byte("CANARY")) ||
		bytes.Contains(copied, []byte("761284")) {
		t.Fatal("clipboard unsafe or different from preview")
	}

	// A clipboard-only suffix without a newline must survive capture.
	withTail := string(preview) + "CANARY"
	if err := copyToClipboard(withTail); err != nil {
		t.Fatal(err)
	}
	copied, err = os.ReadFile(filepath.Join(dir, "wl-copy.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(copied) != withTail {
		t.Fatal("clipboard fixture lost unterminated tail")
	}
}
