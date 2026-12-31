package daemon

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

func TestDiagnosticsDaemon(t *testing.T) {
	cfg := d2rConfig()
	cfg.SourceID = "CANARY-host"
	cfg.Games["CANARY-game"] = GameConfig{SavePath: "/home/CANARY/saves", FileExtensions: []string{"CANARY"}}
	ws := newFakeWSClient()
	runner := &fakeRunner{
		errors: map[string]error{
			"d2r": fmt.Errorf(
				"CANARY-wrapped: %w",
				&PluginError{Type: "PARSE_ERROR_TYPE_CORRUPT_FILE", Message: "CANARY-stderr"},
			),
		},
	}
	var stderr bytes.Buffer
	d := New(
		cfg,
		&fakeFS{},
		newFakeWatcher(),
		runner,
		ws,
		&fakePluginManager{},
		nil,
		slog.New(slog.NewJSONHandler(&stderr, nil)),
	)
	const path = "/home/CANARY/character"
	d.parseAndPush(t.Context(), "d2r", path, "CANARY.sav", []byte("CANARY-data"), false)
	failure := ws.sentProto("parseFailed", 0)
	if failure == nil || strings.Contains(failure.GetParseFailed().Message, "CANARY") {
		t.Fatal("missing or unsafe parse diagnostic")
	}
	delete(runner.errors, "d2r")
	runner.results = map[string]*GameState{
		"d2r": {
			Sections: map[string]Section{},
			Summary:  "CANARY-summary",
			Identity: Identity{GameID: "d2r", SaveName: "CANARY-name"},
		},
	}
	d.parseAndPush(t.Context(), "d2r", path, "CANARY.sav", []byte("CANARY-data"), false)
	if strings.Contains(stderr.String(), "CANARY") {
		t.Error("sensitive value in daemon diagnostics")
	}
	for _, want := range []string{"corrupt_file", "parse completed", "0.1.0", "recovery"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("daemon missing %s", want)
		}
	}
	rec := httptest.NewRecorder()
	StatusHandler(d).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if strings.Contains(rec.Body.String(), "CANARY") || strings.Contains(rec.Body.String(), "d2r") ||
		!strings.Contains(rec.Body.String(), "wsConnected") {
		t.Error("unsafe or incomplete status")
	}
}

type diagnosticWatchError struct {
	*fakeWatcher
	calls int
}

func (e *diagnosticWatchError) Error() string {
	e.calls++
	return "CANARY-nested-error"
}

func (e *diagnosticWatchError) Remove(string) error { return e }

func TestDiagnosticsWatchAndUpload(t *testing.T) {
	probe := &diagnosticWatchError{fakeWatcher: newFakeWatcher()}
	var stderr bytes.Buffer
	handler := slog.NewJSONHandler(&stderr, &slog.HandlerOptions{Level: slog.LevelDebug})
	ring := localapi.NewDaemonRingBuffer(20, handler, "1.2.3")
	ws := newFakeWSClient()
	d := New(d2rConfig(), d2rFS(), probe, d2rRunner(), ws, &fakePluginManager{}, nil, slog.New(ring))
	ctx := t.Context()
	d.scanError(ctx, &scanBatch{id: "d2r"}, probe)
	d.dropWatch(ctx, "/CANARY")
	d.watchFailure(ctx, probe)
	scan := d.beginScan("d2r", "/CANARY", false)
	d.readFailure(ctx, scan, probe)
	d.endScan(scan)
	ws.failNextSend = probe
	d.parseAndPush(ctx, "d2r", "/CANARY", "CANARY.d2s", []byte("CANARY"), true)
	if probe.calls != 0 {
		t.Errorf("formatted nested errors %d times before sanitization", probe.calls)
	}
	for _, output := range []string{stderr.String(), localapi.FormatDiagnostics(ring.Entries())} {
		if strings.Contains(output, "CANARY") {
			t.Error("sensitive value in watch or upload diagnostics")
		}
		for _, want := range []string{
			"save directory unavailable", "remove stale watch", "watch events lost", "failed to read save",
			"save write failed", "read permissions", "connection",
		} {
			if !strings.Contains(output, want) {
				t.Errorf("missing diagnostic %q", want)
			}
		}
	}
}

func TestDiagnosticsUpdateFailure(t *testing.T) {
	for _, tc := range []struct {
		step UpdateError
		want string
	}{
		{ErrUpdateSignature, "signature"}, {ErrUpdateOrigin, "origin"}, {ErrUpdateVersion, "version check"}, {ErrUpdateChecksum, "checksum"}, {ErrUpdateStorage, "disk space"}, {ErrUpdateDownload, "download"}, {"CANARY", "retry"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			ws := newFakeWSClient()
			ring := localapi.NewDaemonRingBuffer(5, slog.NewJSONHandler(&bytes.Buffer{}, nil), "1.2.3")
			updater := &fakeUpdater{applyErr: fmt.Errorf("nested CANARY: %w", tc.step)}
			d := New(
				d2rConfig(),
				&fakeFS{},
				newFakeWatcher(),
				&fakeRunner{},
				ws,
				&fakePluginManager{},
				updater,
				slog.New(ring),
			)
			if err := d.installComponents(
				t.Context(),
				&CheckResult{Daemon: &UpdateInfo{Version: "1.3.0"}},
			); err == nil {
				t.Fatal("failed installation reported success")
			}
			failure := ws.sentProto("sourceUpdateFailed", 0).GetSourceUpdateFailed()
			if failure == nil {
				t.Fatal("missing update event")
			}
			for _, got := range []string{failure.Message, localapi.FormatDiagnostics(ring.Entries())} {
				if strings.Contains(got, "CANARY") || !strings.Contains(got, tc.want) ||
					(tc.step != ErrUpdateStorage && strings.Contains(got, "disk space")) {
					t.Errorf("unsafe or misleading diagnostic: %q", got)
				}
			}
		})
	}
}
