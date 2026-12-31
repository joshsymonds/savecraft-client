package localapi

import (
	"log/slog"
	"strings"
	"testing"
)

func TestDiagnosticsCachedFallback(t *testing.T) {
	ring := NewDaemonRingBuffer(1, testHandler{}, "1.2.3")
	slog.New(ring).Warn("plugin missing from manifest; loading cached", "game_id", "CANARY", "version", "2.0.0")
	text := FormatDiagnostics(ring.Entries())
	if !strings.Contains(text, "missing from manifest; loading cached") ||
		!strings.Contains(text, "component=plugins") ||
		!strings.Contains(text, "recovery=") ||
		strings.Contains(text, "CANARY") ||
		strings.Contains(text, "2.0.0") {
		t.Errorf("lost or unsafe fallback warning: %q", text)
	}
}
