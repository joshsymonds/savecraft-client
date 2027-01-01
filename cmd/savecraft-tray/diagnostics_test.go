package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

func TestDiagnosticsLegacyClipboard(t *testing.T) {
	got := formatLogEntries([]localapi.LogEntry{
		{
			Time:    "CANARY-time",
			Level:   "CANARY-level",
			Message: "CANARY-message",
			Attrs:   map[string]any{"error": map[string]any{"cause": "sct_CANARY"}},
		},
		{
			Time:    "2026-12-31T01:02:03Z",
			Level:   "ERROR",
			Message: "plugin parse failed",
			Attrs: map[string]any{
				"error_type": "resource_limit",
				"link_url":   "https://example.invalid/link/761284",
				"summary":    "CANARY",
				"component":  "CANARY",
				"recovery":   "CANARY",
			},
		},
	})
	if strings.Contains(got, "CANARY") || strings.Contains(got, "761284") {
		t.Error("untrusted legacy log reached clipboard formatter")
	}
	for _, want := range []string{"plugin parse failed", "resource_limit", "recovery", "2026-12-31"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestDiagnosticsReview(t *testing.T) {
	// Each response differs, so copying a second request cannot match the review.
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/logs" {
			t.Errorf("unexpected request: %s", r.URL.Path)
		}

		fmt.Fprintf(
			w,
			`{"entries":[{"time":"2026-12-31T01:02:%02dZ","level":"WARN","msg":"websocket dial failed, retrying","attrs":{"error":{"cause":"CANARY"},"link_code":"761284","version":"1.2.3"}}]}`,
			requests.Add(1),
		)
	}))
	defer srv.Close()

	offline := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }),
	)
	defer offline.Close()
	for _, tc := range []struct {
		name                             string
		status                           int
		approve, previewFails, copyFails bool
		wantPreviews, wantCopies         int
		wantErr                          bool
	}{
		{"confirm", 200, true, false, false, 1, 1, false},
		{"cancel", 200, false, false, false, 1, 0, false},
		{"dialog failed", 200, true, true, false, 1, 0, true},
		{"clipboard failed", 200, true, false, true, 1, 1, true},
		{"unavailable", 503, true, false, false, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := srv.URL
			if tc.status != http.StatusOK {
				url = offline.URL
			}
			var stderr bytes.Buffer
			a := newTrayApp(localapi.NewClient(url), &stderr)
			before := requests.Load()
			var seen string
			var previews, copies int
			err := a.reviewDiagnostics(t.Context(), func(text string) (bool, error) {
				previews++
				seen = text
				if strings.Contains(text, "CANARY") || strings.Contains(text, "761284") ||
					!strings.Contains(text, "websocket dial failed") {
					t.Error("unsafe or unhelpful preview")
				}
				if tc.previewFails {
					return true, fmt.Errorf("dialog CANARY")
				}
				return tc.approve, nil
			}, func(text string) error {
				copies++
				if seen == "" || text != seen {
					t.Error("clipboard differs from preview")
				}
				if tc.copyFails {
					return fmt.Errorf("clipboard CANARY")
				}
				return nil
			})
			if tc.status == http.StatusOK && requests.Load() != before+1 {
				t.Error("expected exactly one snapshot")
			}
			if (err != nil) != tc.wantErr || previews != tc.wantPreviews || copies != tc.wantCopies ||
				strings.Contains(stderr.String(), "CANARY") {
				t.Errorf("err=%v previews=%d copies=%d stderr=%s", err, previews, copies, stderr.String())
			}
		})
	}
}
