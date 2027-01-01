package localapi

import (
	"log/slog"
	"maps"
	"sync"
)

// DefaultBufferSize is the default number of log entries to retain.
const DefaultBufferSize = 1000

// LogEntry is a single captured log line.
type LogEntry struct {
	Time    string         `json:"time"`
	Level   string         `json:"level"`
	Message string         `json:"msg"`
	Attrs   map[string]any `json:"attrs,omitempty"`
}

// ringState holds the shared mutable state of a ring buffer.
type ringState struct {
	mu      sync.RWMutex
	entries []LogEntry
	size    int
	pos     int
	full    bool
}

// RingBuffer is a slog.Handler that captures log entries in a
// fixed-size circular buffer while delegating to an inner handler.
type RingBuffer struct {
	*diagnosticHandler
	state *ringState
}

// NewRingBuffer captures only sanitized events and forwards them to inner.
func NewRingBuffer(size int, inner slog.Handler) *RingBuffer {
	st := &ringState{entries: make([]LogEntry, size), size: size}
	return &RingBuffer{state: st, diagnosticHandler: &diagnosticHandler{inner: inner, capture: st.append}}
}

// NewDaemonRingBuffer attaches the compiled version even after startup
// messages rotate out of the buffer.
func NewDaemonRingBuffer(size int, inner slog.Handler, version string) *RingBuffer {
	rb := NewRingBuffer(size, inner)
	rb.version = DiagnosticVersion(version)
	return rb
}

func (st *ringState) append(entry LogEntry) {
	st.mu.Lock()
	st.entries[st.pos] = entry
	st.pos = (st.pos + 1) % st.size
	if st.pos == 0 && !st.full {
		st.full = true
	}
	st.mu.Unlock()
}

// Entries returns a copy of all captured log entries in chronological order.
func (rb *RingBuffer) Entries() []LogEntry {
	return rb.entries(cloneAttrs)
}

func (rb *RingBuffer) entries(clone func([]LogEntry)) []LogEntry {
	st := rb.state
	st.mu.RLock()

	entries := st.entries[:st.pos]
	if st.full {
		entries = st.entries
	}
	result := make([]LogEntry, len(entries))
	if st.full {
		copy(result, entries[st.pos:])
		copy(result[st.size-st.pos:], entries[:st.pos])
	} else {
		copy(result, entries)
	}

	st.mu.RUnlock()

	// Appends replace whole entries, so the copy retains immutable maps
	// even when a writer reuses a slot during cloning.
	clone(result)
	return result
}

func cloneAttrs(entries []LogEntry) {
	for i := range entries {
		entries[i].Attrs = maps.Clone(entries[i].Attrs)
	}
}
