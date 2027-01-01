package localapi

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestDiagnosticsUnknownRejection(t *testing.T) {
	var journal bytes.Buffer
	ring := NewDaemonRingBuffer(1, slog.NewTextHandler(&journal, nil), "1.2.3")
	const untrusted = "PUSH_SAVE_ERROR_TOO_LARGE_CANARY"
	slog.New(ring).Warn(SaveRejected, "error_type", untrusted)
	entries := ring.Entries()
	if len(entries) != 1 || entries[0].Attrs["error_type"] != unknownValue {
		t.Fatalf("unrecognized reason in ring: %+v", entries)
	}

	// The preview must revalidate categories and advice from older daemons.
	entries[0].Attrs["error_type"] = untrusted
	entries[0].Attrs["recovery"] = "CANARY"
	for _, got := range []string{journal.String(), FormatDiagnostics(entries)} {
		if strings.Contains(got, "CANARY") || !strings.Contains(got, "error_type=unknown") ||
			!strings.Contains(got, "component=upload") {
			t.Errorf("unsafe or missing rejection diagnostic: %s", got)
		}
	}
}

func TestDiagnosticsUploadConflict(t *testing.T) {
	var journal bytes.Buffer
	ring := NewDaemonRingBuffer(1, slog.NewTextHandler(&journal, nil), "1.2.3")
	const conflict = "PUSH_SAVE_ERROR_CONFLICT"
	slog.New(ring).Warn(SaveRejected, "error_type", conflict)
	got := FormatDiagnostics(ring.Entries())
	if !strings.Contains(got, conflict) || !strings.Contains(got, "Cloud copy kept") {
		t.Fatalf("missing conflict or advice: %s", got)
	}
}
