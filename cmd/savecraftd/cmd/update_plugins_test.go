package cmd

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestUpdatePluginsCommand(t *testing.T) {
	diagnosticHome(t)
	for _, tc := range []struct {
		name                  string
		status                int
		body, output, failure string
	}{
		{"updated", 200, `{"updated":["d2r","rimworld"]}`, "Updated: d2r, rimworld\n", ""},
		{"current", 200, `{"updated":[]}`, "All plugins are up to date.\n", ""},
		{"failure", 200, `{"error":"plugin update failed"}`, "", "retry the plugin update"},
		{"partial", 500, `{"updated":["d2r"],"failed":["CANARY"],"error":"plugin update failed"}`, "Updated: d2r\nFailed: CANARY\n", "retry the plugin update"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				path := "/update-plugins"
				if runtime.GOOS == "windows" {
					path = "/profile" + path
					const header = "X-Savecraft-Profile"
					if r.Header.Get(header) == "" {
						t.Error("missing plugin update profile")
					}
					w.Header().Set(header, r.Header.Get(header))
				}
				if r.Method != http.MethodPost || r.URL.Path != path {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()

			_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("SAVECRAFT_STATUS_PORT", port)
			cmd := buildUpdatePluginsCommand("plugin-test", "0")
			var output, diagnostics strings.Builder
			cmd.SetOut(&output)
			cmd.SetErr(&diagnostics)
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			cmd.SetArgs([]string{})
			err = executeCommand(cmd, "1.2.3")
			if tc.failure == "" && diagnostics.Len() != 0 {
				t.Errorf("unexpected diagnostics on success: %q", diagnostics.String())
			}
			if strings.Contains(diagnostics.String(), "CANARY") {
				t.Error("local plugin identifier reached stderr")
			}
			if hits.Load() != 1 || (err != nil) != (tc.failure != "") || output.String() != tc.output ||
				(tc.failure != "" && !strings.Contains(diagnostics.String(), tc.failure)) {
				t.Fatalf(
					"hits %d, output %q, diagnostics %q, err %v",
					hits.Load(),
					output.String(),
					diagnostics.String(),
					err,
				)
			}
		})
	}
}
