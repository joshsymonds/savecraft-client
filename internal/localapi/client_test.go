package localapi

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClient_Boot(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetState(StateRunning)

	ts := httptest.NewServer(srv.mux)
	defer ts.Close()

	client := NewClient(ts.URL)
	resp, err := client.Boot(context.Background())
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if resp.State != StateRunning {
		t.Errorf("state = %q, want %q", resp.State, StateRunning)
	}
}

func TestClient_Boot_Error(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetError("registration failed")

	ts := httptest.NewServer(srv.mux)
	defer ts.Close()

	client := NewClient(ts.URL)
	resp, err := client.Boot(context.Background())
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if resp.State != StateError {
		t.Errorf("state = %q, want %q", resp.State, StateError)
	}
	if resp.Error != "registration failed" {
		t.Errorf("error = %q, want %q", resp.Error, "registration failed")
	}
}

func TestClient_Link_Registered(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetRegistered("123456", "https://savecraft.gg/link/123456", "2099-03-03T12:20:00Z")

	ts := httptest.NewServer(srv.mux)
	defer ts.Close()

	client := NewClient(ts.URL)
	resp, status, err := client.Link(context.Background())
	if err != nil {
		t.Fatalf("Link: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("status = %d, want 200", status)
	}
	if resp.LinkCode != "123456" {
		t.Errorf("linkCode = %q, want %q", resp.LinkCode, "123456")
	}
}

func TestClient_Link_NotReady(t *testing.T) {
	srv := NewServer("localhost:0", nil)

	ts := httptest.NewServer(srv.mux)
	defer ts.Close()

	client := NewClient(ts.URL)
	resp, status, err := client.Link(context.Background())
	if err != nil {
		t.Fatalf("Link: %v", err)
	}
	if status != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", status)
	}
	if resp.Error != "source not yet registered" {
		t.Errorf("error = %q, want %q", resp.Error, "source not yet registered")
	}
}

func TestClient_Link_AlreadyRegistered(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetLinked()

	ts := httptest.NewServer(srv.mux)
	defer ts.Close()

	client := NewClient(ts.URL)
	resp, status, err := client.Link(context.Background())
	if err != nil {
		t.Fatalf("Link: %v", err)
	}
	if status != http.StatusNotFound {
		t.Errorf("status = %d, want 404", status)
	}
	if resp.Error != "source was already registered" {
		t.Errorf("error = %q, want %q", resp.Error, "source was already registered")
	}
}

func TestClient_Logs(t *testing.T) {
	inner := testHandler{}
	rb := NewRingBuffer(10, inner)
	logger := slog.New(rb)

	srv := NewServer("localhost:0", nil)
	srv.SetRingBuffer(rb)

	logger.Info("config update received")

	ts := httptest.NewServer(srv.mux)
	defer ts.Close()

	client := NewClient(ts.URL)
	entries, err := client.Logs(context.Background())
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	if entries[0].Message != "config update received" {
		t.Errorf("msg = %q, want %q", entries[0].Message, "config update received")
	}
}

func TestClient_Shutdown(t *testing.T) {
	done := make(chan struct{})
	srv := NewServer("localhost:0", nil)
	srv.SetShutdownFunc(func() { close(done) })

	ts := httptest.NewServer(srv.mux)
	defer ts.Close()

	client := NewClient(ts.URL)
	err := client.Shutdown(context.Background())
	if err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("shutdown callback was not called within 1s")
	}
}

func TestClient_Restart(t *testing.T) {
	var called bool
	srv := NewServer("localhost:0", nil)
	srv.SetRestartFunc(func() error {
		called = true
		return nil
	})

	ts := httptest.NewServer(srv.mux)
	defer ts.Close()

	client := NewClient(ts.URL)
	err := client.Restart(context.Background())
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if !called {
		t.Error("restart callback was not called")
	}
}

func TestClient_Shutdown_NotAvailable(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	// No SetShutdownFunc → server returns 503 with OK=false

	ts := httptest.NewServer(srv.mux)
	defer ts.Close()

	client := NewClient(ts.URL)
	err := client.Shutdown(context.Background())
	if err == nil {
		t.Fatal("expected error when shutdown not available")
	}

	want := "shutdown: shutdown not available"
	if err.Error() != want {
		t.Errorf("err = %q, want %q", err.Error(), want)
	}
}

func TestClient_Restart_Error(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetRestartFunc(func() error {
		return fmt.Errorf("restart failed")
	})

	ts := httptest.NewServer(srv.mux)
	defer ts.Close()

	client := NewClient(ts.URL)
	err := client.Restart(context.Background())
	if err == nil {
		t.Fatal("expected error when restart fails")
	}

	want := "restart: restart failed"
	if err.Error() != want {
		t.Errorf("err = %q, want %q", err.Error(), want)
	}
}

func TestClient_ConnectionRefused(t *testing.T) {
	client := NewClient("http://localhost:1") // nothing listening

	_, err := client.Boot(context.Background())
	if err == nil {
		t.Fatal("expected error for connection refused")
	}
}

type logStreamTransport struct {
	body io.Reader
}

func (tr logStreamTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode:    http.StatusOK,
		ContentLength: -1,
		Body:          io.NopCloser(tr.body),
	}, nil
}

func TestClient_LogsOversizedLegacyStream(t *testing.T) {
	// Reuse the summary so the fixture itself doesn't allocate 100 MiB.
	summary := strings.Repeat("x", 512<<10)
	parts := []io.Reader{strings.NewReader(`{"entries":[`)}
	for i := range 100 {
		if i > 0 {
			parts = append(parts, strings.NewReader(","))
		}
		parts = append(parts,
			strings.NewReader(`{"msg":"parse completed","attrs":{"summary":"`),
			strings.NewReader(summary),
			strings.NewReader(`"}},{"msg":"pushing save data","attrs":{"summary":"`),
			strings.NewReader(summary),
			strings.NewReader(`"}}`))
	}
	parts = append(parts, strings.NewReader(`]}`))
	const readBudget = (4 << 20) + 1
	stream := &io.LimitedReader{R: io.MultiReader(parts...), N: 101 << 20}
	before := stream.N
	client := NewClient("http://localhost")
	client.http.Transport = logStreamTransport{body: stream}
	entries, err := client.Logs(t.Context())
	if got := before - stream.N; got > readBudget {
		t.Errorf("read %d bytes, want at most %d", got, readBudget)
	}
	if entries != nil || err == nil || err.Error() != "logs response too large" {
		t.Fatalf("got %d entries, error %v, want only a safe size error", len(entries), err)
	}
}

func TestClient_LogsFullRing(t *testing.T) {
	rb := NewRingBuffer(DefaultBufferSize, testHandler{})
	logger := slog.New(rb)
	for range DefaultBufferSize {
		logger.Warn("parse completed")
	}
	srv := NewServer("localhost:0", nil)
	srv.SetRingBuffer(rb)
	ts := httptest.NewServer(srv.mux)
	defer ts.Close()

	entries, err := NewClient(ts.URL).Logs(t.Context())
	if err != nil || len(entries) != DefaultBufferSize {
		t.Fatalf("got %d entries, error %v, want full ring", len(entries), err)
	}
	for i, entry := range entries {
		if entry.Message != "parse completed" || entry.Attrs["component"] != "parser" {
			t.Fatalf("incorrect entry at index %d", i)
		}
	}
}
