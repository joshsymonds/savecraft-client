package daemon

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

type registrationError struct{ *diagnosticWatchError }

func (w registrationError) Add(string) error { return w.diagnosticWatchError }

func TestDiagnosticsScanFailures(t *testing.T) {
	for _, tc := range []struct{ step, game, event string }{
		{"register", "d2r", "save directory unavailable"},
		{"inventory", "d2r", "save directory unavailable"},
		{"enumerate members", "palworld", "save directory unavailable"},
		{"read member", "palworld", "failed to read save"},
	} {
		t.Run(tc.step, func(t *testing.T) {
			f := newSyncFixture(tc.game)
			var stderr bytes.Buffer
			ring := localapi.NewDaemonRingBuffer(20, slog.NewTextHandler(&stderr, nil), "1.2.3")
			f.d.log = slog.New(ring)
			probe := &diagnosticWatchError{fakeWatcher: newFakeWatcher()}
			switch tc.step {
			case "register":
				f.d.watcher = registrationError{probe}
			case "inventory", "enumerate members":
				f.d.fs = &flakyTree{fakeFS: f.fs, denied: filepath.Dir(f.member), err: probe}
			case "read member":
				f.fs.readErrs = map[string]error{f.member: probe}
			}
			f.d.scanGame(t.Context(), f.game, f.d.cfg.Games[f.game], false)
			if probe.calls != 0 {
				t.Fatalf("formatted the underlying error %d times", probe.calls)
			}
			for _, got := range []string{stderr.String(), localapi.FormatDiagnostics(ring.Entries())} {
				if !strings.Contains(got, tc.event) || strings.Contains(got, "CANARY") {
					t.Errorf("missing or unsafe %s diagnostic: %s", tc.step, got)
				}
			}
		})
	}
}

func TestDiagnosticsReleaseCheck(t *testing.T) {
	f := newSyncFixture("d2r")
	probe := &diagnosticWatchError{}
	f.d.updater = &fakeUpdater{checkErr: probe}
	var stderr bytes.Buffer
	ring := localapi.NewDaemonRingBuffer(5, slog.NewTextHandler(&stderr, nil), "1.2.3")
	f.d.log = slog.New(ring)
	f.d.checkSelfUpdate(t.Context())
	if probe.calls != 0 {
		t.Fatal("formatted the manifest fetch error")
	}
	for _, got := range []string{stderr.String(), localapi.FormatDiagnostics(ring.Entries())} {
		if !strings.Contains(got, "component update failed") || !strings.Contains(got, "component=updater") ||
			!strings.Contains(got, "version=1.2.3") || !strings.Contains(got, "signed release") ||
			strings.Contains(got, "CANARY") {
			t.Errorf("missing or unsafe release diagnostic: %s", got)
		}
	}
}

func TestDiagnosticsUploadRejections(t *testing.T) {
	for _, tc := range []struct {
		reason pb.PushSaveError
		advice string
	}{
		{pb.PushSaveError_PUSH_SAVE_ERROR_TOO_LARGE, "save size"},
		{pb.PushSaveError_PUSH_SAVE_ERROR_SAVE_REMOVED, "Restore"},
		{pb.PushSaveError_PUSH_SAVE_ERROR_INVALID_INPUT, "plugin updates"},
		{pb.PushSaveError_PUSH_SAVE_ERROR_TOO_MANY_SECTIONS, "number of sections"},
	} {
		t.Run(tc.reason.String(), func(t *testing.T) {
			f := newSyncFixture("d2r")
			var stderr bytes.Buffer
			ring := localapi.NewDaemonRingBuffer(1, slog.NewTextHandler(&stderr, nil), "1.2.3")
			f.d.log = slog.New(ring)
			f.event(t)
			f.reject(t, f.push(t, 0), tc.reason)
			api := localapi.NewServer("127.0.0.1:0", nil)
			api.SetRingBuffer(ring)
			if err := api.Start("1.2.3"); err != nil {
				t.Fatal(err)
			}
			defer api.Shutdown(t.Context())
			entries, err := localapi.NewClient("http://" + api.Addr()).Logs(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].Message != "save rejected" || entries[0].Level != "WARN" ||
				entries[0].Attrs["component"] != "upload" || entries[0].Attrs["error_type"] != tc.reason.String() {
				t.Fatalf("unexpected /logs: %+v", entries)
			}
			for _, got := range []string{stderr.String(), localapi.FormatDiagnostics(entries)} {
				for _, want := range []string{"save rejected", "component=upload", tc.reason.String(), tc.advice} {
					if !strings.Contains(got, want) {
						t.Errorf("missing %q in %s", want, got)
					}
				}
			}
		})
	}
}

func checkWaitingForConfig(t *testing.T, d *Daemon) {
	t.Helper()
	rec := httptest.NewRecorder()
	StatusHandler(d).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	var status DaemonStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if !status.WSConnected || status.Delivery != (DeliveryStatus{ConfigPending: true}) ||
		d.DeliveryTitle() != "Waiting for game configuration" {
		t.Fatalf("enrollment wait missing from status %s or title %q", rec.Body.String(), d.DeliveryTitle())
	}
}
