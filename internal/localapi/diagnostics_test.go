package localapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type diagnosticProbe struct{ calls int }

func (p *diagnosticProbe) LogValue() slog.Value {
	p.calls++
	return slog.StringValue("CANARY-lazy")
}

type diagnosticProbeError struct{ calls int }

func (p *diagnosticProbeError) Error() string {
	p.calls++
	return "read /home/CANARY-name: Bearer sct_CANARY-auth"
}

func TestDiagnosticsBoundaries(t *testing.T) {
	var journal bytes.Buffer
	rb := NewRingBuffer(10, slog.NewJSONHandler(&journal, nil))
	logger := slog.New(rb)
	var withValue, eventValue diagnosticProbe
	var cause diagnosticProbeError
	child := logger.With("source_uuid", "CANARY-source", "lazy", &withValue).WithGroup("CANARY-group")
	child.Error("plugin parse failed", "game_id", "CANARY-game", "error_type", "corrupt_file",
		"save_path", `C:\Users\CANARY-user\character.sav`, "summary", "CANARY-summary",
		"event_lazy", &eventValue, "detail", slog.GroupValue(slog.Any("cause", &cause)),
		"error", "parser stderr: CANARY-contents", "canary_key", "value", "link_code", 761284)
	logger.Info("source registered", "link_url", "https://example.invalid/link/761284")
	logger.Info("daemon starting", "version", "1.2.3", "source_id", "CANARY-id")
	logger.Warn("CANARY-message", "version", "1.2.3-CANARY", "count", 761284)
	nested := errors.Join(&cause)
	logger.Warn("failed to read cached plugin missing from manifest", slog.Any("error", nested))
	logger.Warn("websocket dial failed, retrying", slog.Any("error", nested))
	if withValue.calls != 0 || eventValue.calls != 0 || cause.calls != 0 {
		t.Errorf("expected no calls before sanitizing, got With.LogValue=%d, event.LogValue=%d, cause.Error=%d",
			withValue.calls, eventValue.calls, cause.calls)
	}
	s := NewServer("localhost:0", nil)
	s.SetRingBuffer(rb)
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/logs", nil))
	for sink, data := range map[string]string{"journal": journal.String(), "ring": fmt.Sprint(rb.Entries()), "logs": rec.Body.String()} {
		for _, forbidden := range []string{"CANARY", "761284", "example.invalid", "canary_key"} {
			if strings.Contains(data, forbidden) {
				t.Errorf("%s contained %s", sink, forbidden)
			}
		}
		for _, want := range []string{
			"plugin parse failed", "corrupt_file", "component", "recovery", "1.2.3",
			"failed to read cached plugin missing from manifest", "websocket dial failed, retrying",
		} {
			if !strings.Contains(data, want) {
				t.Errorf("%s missing %q", sink, want)
			}
		}
	}
}

func TestDiagnosticsLocalErrors(t *testing.T) {
	s := NewServer("localhost:0", nil)
	s.SetError("dial https://CANARY.invalid")
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boot", nil))
	if strings.Contains(rec.Body.String(), "CANARY") {
		t.Error("boot leaked nested error")
	}
}

func TestDiagnosticsServerErrorLog(t *testing.T) {
	var journal bytes.Buffer
	srv := NewServer("localhost:0", slog.New(slog.NewTextHandler(&journal, nil)))
	srv.srv.ErrorLog.Print("http: CANARY-header")
	srv.SetRepairFunc(
		func(context.Context) (string, string, string, error) { return "", "", "", fmt.Errorf("CANARY-cause") },
	)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/repair", nil)
	req.Header.Set("X-Savecraft-Action", "change-account")
	srv.mux.ServeHTTP(rec, req)
	if strings.Contains(journal.String()+rec.Body.String(), "CANARY") ||
		!strings.Contains(journal.String(), "repair failed") {
		t.Error("unsafe or missing local API diagnostic")
	}
}

func TestDiagnosticsPairingAndPreview(t *testing.T) {
	const version = "0.0.0-dev.9.abcdef1"
	const code = "761284"
	link := BuildLinkURL("https://example.invalid", code)
	rb := NewDaemonRingBuffer(3, testHandler{}, version)
	logger := slog.New(rb)
	server := NewServer("localhost:0", logger)
	server.SetRingBuffer(rb)
	server.SetRegistered(code, link, time.Now().Add(time.Hour).Format(time.RFC3339))
	ts := httptest.NewServer(server.mux)
	defer ts.Close()
	client := NewClient(ts.URL)
	pairing, status, err := client.Link(t.Context())
	if err != nil || status != http.StatusOK || pairing.LinkURL != link || pairing.LinkCode != code {
		t.Fatal("intentional pairing surface lost the code or URL")
	}
	logger.Info("daemon starting")
	logger.Info("source registered", slog.String("link_url", link))
	logger.Warn("websocket dial failed, retrying", slog.String("error", "sct_CANARY"))
	logger.Error("plugin parse failed", slog.String("error_type", "CANARY"))
	entries, err := client.Logs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	preview := FormatDiagnostics(entries)
	if strings.Contains(preview, code) || strings.Contains(preview, "CANARY") ||
		strings.Contains(preview, "example.invalid") {
		t.Error("unsafe preview")
	}
	for _, want := range []string{version, "component=pairing", "component=connection", "error_type=parse_error", "recovery="} {
		if !strings.Contains(preview, want) {
			t.Errorf("preview missing %q after startup rotated out", want)
		}
	}
}
