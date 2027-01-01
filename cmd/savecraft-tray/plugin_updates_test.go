package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

func TestTrayPluginUpdateResults(t *testing.T) {
	for _, tc := range []struct {
		body string
		want string
	}{
		{`{"updated":["d2r"],"failed":["rimworld"],"error":"plugin update failed"}`, "Failed: rimworld. Updated: d2r"},
		{`{"updated":["rimworld"]}`, "Updated: rimworld"},
		{`{"updated":[]}`, "All plugins up to date"},
		{`{"error":"legacy failure"}`, "Plugin update failed"},
		{`{}`, "Plugin update failed"},
	} {
		srv := httptest.NewServer(
			http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(tc.body)) }),
		)
		app := trayApp{client: localapi.NewClient(srv.URL), logger: slog.New(slog.DiscardHandler)}
		got := app.doUpdatePlugins(t.Context())
		srv.Close()
		if got != tc.want {
			t.Errorf("result for %s = %q, want %q", tc.body, got, tc.want)
		}
	}
}
