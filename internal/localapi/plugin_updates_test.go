package localapi

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
)

type partialUpdateError struct{}

func (partialUpdateError) Error() string         { return "cannot write /private/path" }
func (partialUpdateError) FailedGames() []string { return []string{"rimworld"} }

func TestDiagnosticsPluginUpdateFailure(t *testing.T) {
	var journal bytes.Buffer
	ring := NewDaemonRingBuffer(10, slog.NewTextHandler(&journal, nil), "1.2.3")
	logger := slog.New(ring)
	// A directory where a module should be fails the read on every platform.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "CANARY", "parser.wasm"), 0o700); err != nil {
		t.Fatal(err)
	}
	manager := pluginmgr.NewManager(nil, nil, nil, nil, logger)
	manager.SetLocalDir(dir)
	api := NewServer("localhost:0", logger)
	api.SetRingBuffer(ring)
	api.SetUpdatePluginsFunc(func(ctx context.Context) ([]string, error) {
		_, err := manager.CheckForUpdates(ctx)
		return nil, err
	})
	srv := httptest.NewServer(api.mux)
	defer srv.Close()
	client := NewClient(srv.URL)
	result, err := client.UpdatePlugins(t.Context())
	if err == nil || result == nil || !slices.Equal(result.Failed, []string{"CANARY"}) {
		t.Fatalf("expected a named plugin failure, got %+v, %v", result, err)
	}
	entries, err := client.Logs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	preview := FormatDiagnostics(entries)
	if strings.Contains(journal.String()+fmt.Sprint(entries)+preview, "CANARY") {
		t.Error("plugin identifier or path reached diagnostics")
	}
	for _, event := range []string{"plugin update check failed", "plugin update failed"} {
		found := false
		for line := range strings.Lines(preview) {
			fields := strings.Fields(line)
			if strings.Contains(line, event) && slices.Contains(fields, "component=plugins") &&
				slices.Contains(fields, "version=1.2.3") &&
				strings.Contains(line, "recovery=Check network and disk access") {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing actionable %q in preview of %+v", event, entries)
		}
	}
}

func TestUpdatePluginsPartialRetry(t *testing.T) {
	api := NewServer("localhost:0", nil)
	api.SetUpdatePluginsFunc(func(context.Context) ([]string, error) {
		return []string{"d2r"}, fmt.Errorf("batch: %w", partialUpdateError{})
	})
	srv := httptest.NewServer(api.mux)
	defer srv.Close()
	client := NewClient(srv.URL)
	resp, err := client.UpdatePlugins(t.Context())
	if err == nil || !strings.Contains(err.Error(), "rimworld") || strings.Contains(err.Error(), "/private") ||
		resp == nil ||
		!slices.Equal(resp.Updated, []string{"d2r"}) ||
		!slices.Equal(resp.Failed, []string{"rimworld"}) ||
		strings.Contains(resp.Error, "/private") {
		t.Errorf("partial result = %+v, %v, want d2r updated and rimworld failed without local details", resp, err)
	}
	api.SetUpdatePluginsFunc(func(context.Context) ([]string, error) { return []string{"rimworld"}, nil })
	resp, err = client.UpdatePlugins(t.Context())
	if err != nil || len(resp.Failed) != 0 || !slices.Equal(resp.Updated, []string{"rimworld"}) || resp.Error != "" {
		t.Fatalf("retry = %+v, %v", resp, err)
	}
}

func TestUpdatePluginsRejectsIncompleteResult(t *testing.T) {
	for _, tc := range []struct {
		code int
		body string
	}{
		{500, `{"updated":[]}`}, {200, `{}`}, {200, `{"updated":[],"failed":["d2r"]}`},
	} {
		srv := httptest.NewServer(
			http.HandlerFunc(
				func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.code); fmt.Fprint(w, tc.body) },
			),
		)
		_, err := NewClient(srv.URL).UpdatePlugins(t.Context())
		srv.Close()
		if err == nil {
			t.Errorf("accepted %d %s as all current", tc.code, tc.body)
		}
	}
}

type slowBatch struct{}

func (slowBatch) RoundTrip(r *http.Request) (*http.Response, error) {
	select {
	case <-r.Context().Done():
		return nil, r.Context().Err()
	case <-time.After(35 * time.Second):
		return logStreamTransport{body: strings.NewReader(`{"updated":["d2r"],"failed":["rimworld"]}`)}.RoundTrip(r)
	}
}

func TestSlowManualBatchRetainsResults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := NewClient("http://localhost")
		client.http.Transport = slowBatch{}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		result, err := client.UpdatePlugins(ctx)
		if err == nil || result == nil || !slices.Equal(result.Updated, []string{"d2r"}) ||
			!slices.Equal(result.Failed, []string{"rimworld"}) {
			t.Fatalf("lost slow partial results: %+v %v", result, err)
		}
	})
}
