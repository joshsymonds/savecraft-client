package localapi

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"
)

// testHandler accepts all log records but discards output. Used instead of
// testHandler{} which returns false from Enabled, preventing records
// from reaching the RingBuffer's Handle method.
type testHandler struct {
	level slog.Level
}

func (h testHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level }
func (testHandler) Handle(context.Context, slog.Record) error      { return nil }
func (h testHandler) WithAttrs([]slog.Attr) slog.Handler           { return h }
func (h testHandler) WithGroup(string) slog.Handler                { return h }

func TestRingBuffer_CapturesEntries(t *testing.T) {
	inner := testHandler{}
	rb := NewRingBuffer(10, inner)
	logger := slog.New(rb)

	logger.Info("daemon starting")
	logger.Warn("daemon shutting down")

	entries := rb.Entries()
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	if entries[0].Message != "daemon starting" {
		t.Errorf("entries[0].msg = %q, want %q", entries[0].Message, "daemon starting")
	}
	if entries[0].Level != "INFO" {
		t.Errorf("entries[0].level = %q, want %q", entries[0].Level, "INFO")
	}
	if entries[1].Message != "daemon shutting down" {
		t.Errorf("entries[1].msg = %q, want %q", entries[1].Message, "daemon shutting down")
	}
	if entries[1].Level != "WARN" {
		t.Errorf("entries[1].level = %q, want %q", entries[1].Level, "WARN")
	}
}

func TestRingBuffer_CapturesAttrs(t *testing.T) {
	inner := testHandler{}
	rb := NewRingBuffer(10, inner)
	logger := slog.New(rb)

	logger.Info("daemon starting", slog.String("version", "1.2.3"), slog.String("key", "value"))

	entries := rb.Entries()
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	if entries[0].Attrs["version"] != "1.2.3" || entries[0].Attrs["key"] != nil {
		t.Errorf("unexpected attributes: %v", entries[0].Attrs)
	}
	entries[0].Attrs["version"] = "CANARY"
	if rb.Entries()[0].Attrs["version"] != "1.2.3" {
		t.Error("snapshot modified the ring")
	}
}

func TestRingBuffer_Overflow(t *testing.T) {
	inner := testHandler{}
	rb := NewRingBuffer(3, inner)
	logger := slog.New(rb)

	logger.Info("daemon starting")
	logger.Info("websocket connected")
	logger.Info("watching game")
	logger.Info("parse completed")
	logger.Info("push acknowledged")

	entries := rb.Entries()
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	// Only the newest three events should remain.
	if entries[0].Message != "watching game" {
		t.Errorf("entries[0] = %q, want %q", entries[0].Message, "watching game")
	}
	if entries[1].Message != "parse completed" {
		t.Errorf("entries[1] = %q, want %q", entries[1].Message, "parse completed")
	}
	if entries[2].Message != "push acknowledged" {
		t.Errorf("entries[2] = %q, want %q", entries[2].Message, "push acknowledged")
	}
}

func TestRingBuffer_EmptyEntries(t *testing.T) {
	inner := testHandler{}
	rb := NewRingBuffer(10, inner)

	entries := rb.Entries()
	if len(entries) != 0 {
		t.Fatalf("entries = %d, want 0", len(entries))
	}
}

func TestRingBuffer_ExactCapacity(t *testing.T) {
	inner := testHandler{}
	rb := NewRingBuffer(3, inner)
	logger := slog.New(rb)

	logger.Info("daemon starting")
	logger.Info("websocket connected")
	logger.Info("watching game")

	entries := rb.Entries()
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	if entries[0].Message != "daemon starting" {
		t.Errorf("entries[0] = %q, want %q", entries[0].Message, "daemon starting")
	}
	if entries[2].Message != "watching game" {
		t.Errorf("entries[2] = %q, want %q", entries[2].Message, "watching game")
	}
}

func TestRingBuffer_ConcurrentAccess(t *testing.T) {
	inner := testHandler{}
	rb := NewRingBuffer(100, inner)
	logger := slog.New(rb)

	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				logger.Info("msg")
				rb.Entries()
			}
		}()
	}
	wg.Wait()

	entries := rb.Entries()
	if len(entries) != 100 {
		t.Errorf("entries = %d, want 100 (buffer full from 500 writes)", len(entries))
	}
}

func TestRingBuffer_Enabled(t *testing.T) {
	inner := testHandler{level: slog.LevelWarn}
	rb := NewRingBuffer(10, inner)

	if rb.Enabled(context.Background(), slog.LevelInfo) {
		t.Error("should not be enabled for INFO when inner is WARN")
	}
	if !rb.Enabled(context.Background(), slog.LevelWarn) {
		t.Error("should be enabled for WARN")
	}
}

func TestRingBuffer_HasTimestamp(t *testing.T) {
	inner := testHandler{}
	rb := NewRingBuffer(10, inner)
	logger := slog.New(rb)

	logger.Info("test")

	entries := rb.Entries()
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}

	// Verify the timestamp parses as RFC3339.
	if _, err := time.Parse(time.RFC3339, entries[0].Time); err != nil {
		t.Errorf("time %q is not valid RFC3339: %v", entries[0].Time, err)
	}
}

func TestRingBuffer_WithAttrs_SharesBuffer(t *testing.T) {
	inner := testHandler{}
	rb := NewRingBuffer(10, inner)

	// Create a child handler via WithAttrs — should share the same buffer.
	child := rb.WithAttrs([]slog.Attr{slog.String("component", "test")})
	childLogger := slog.New(child)
	parentLogger := slog.New(rb)

	parentLogger.Info("source registered")
	childLogger.Info("source linked to user")

	entries := rb.Entries()
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	if entries[0].Message != "source registered" {
		t.Errorf("entries[0] = %q, want %q", entries[0].Message, "source registered")
	}
	if entries[1].Message != "source linked to user" {
		t.Errorf("entries[1] = %q, want %q", entries[1].Message, "source linked to user")
	}
}

func TestRingBuffer_WithGroup_SharesBuffer(t *testing.T) {
	inner := testHandler{}
	rb := NewRingBuffer(10, inner)

	child := rb.WithGroup("subsystem")
	childLogger := slog.New(child)
	parentLogger := slog.New(rb)

	parentLogger.Info("plugin updated")
	childLogger.Info("daemon update available")

	entries := rb.Entries()
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	if entries[0].Message != "plugin updated" {
		t.Errorf("entries[0] = %q, want %q", entries[0].Message, "plugin updated")
	}
	if entries[1].Message != "daemon update available" {
		t.Errorf("entries[1] = %q, want %q", entries[1].Message, "daemon update available")
	}
}

func TestRingBuffer_AppendDuringSnapshotClone(t *testing.T) {
	rb := NewRingBuffer(DefaultBufferSize, testHandler{})
	logger := slog.New(rb)
	for range DefaultBufferSize {
		logger.Info("watching game")
	}

	snapshot := rb.entries(func(entries []LogEntry) {
		if !rb.state.mu.TryLock() {
			t.Fatal("attribute cloning blocks appends")
		}
		rb.state.mu.Unlock()
		logger.Info("parse completed")
		cloneAttrs(entries)
	})
	if snapshot[0].Message != "watching game" {
		t.Fatal("append overwrote the oldest snapshot entry")
	}
	snapshot[1].Attrs["component"] = "changed"
	current := rb.Entries()
	if current[DefaultBufferSize-1].Message != "parse completed" {
		t.Fatal("missing append from the current ring")
	}
	if current[0].Attrs["component"] == "changed" {
		t.Fatal("snapshot shares attributes with the ring")
	}
}
