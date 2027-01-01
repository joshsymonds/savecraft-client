package localapi

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHandleBoot_InitialState(t *testing.T) {
	srv := NewServer("localhost:0", nil)

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boot", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var resp BootResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.State != StateStarting {
		t.Errorf("state = %q, want %q", resp.State, StateStarting)
	}
}

func TestHandleBoot_Registering(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetState(StateRegistering)

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boot", nil))

	var resp BootResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.State != StateRegistering {
		t.Errorf("state = %q, want %q", resp.State, StateRegistering)
	}
}

func TestHandleBoot_Error(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetError("connection refused")

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boot", nil))

	var resp BootResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.State != StateError {
		t.Errorf("state = %q, want %q", resp.State, StateError)
	}
	if resp.Error != "daemon startup failed" {
		t.Errorf("error = %q, want %q", resp.Error, "daemon startup failed")
	}
}

func TestHandleLink_BeforeRegistration(t *testing.T) {
	srv := NewServer("localhost:0", nil)

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/link", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}

	var resp LinkResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.State != StateStarting {
		t.Errorf("state = %q, want %q", resp.State, StateStarting)
	}
}

func TestHandleLink_AfterRegistration(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetRegistered("482913", "https://savecraft.gg/link/482913", "2099-03-03T12:20:00Z")

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/link", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var resp LinkResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.LinkCode != "482913" {
		t.Errorf("linkCode = %q, want %q", resp.LinkCode, "482913")
	}
	if resp.LinkURL != "https://savecraft.gg/link/482913" {
		t.Errorf("linkUrl = %q, want %q", resp.LinkURL, "https://savecraft.gg/link/482913")
	}
	if resp.ExpiresAt != "2099-03-03T12:20:00Z" {
		t.Errorf("expiresAt = %q, want %q", resp.ExpiresAt, "2099-03-03T12:20:00Z")
	}
}

func TestHandleLink_AlreadyRegistered(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetLinked()

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/link", nil))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestBuildLinkURL(t *testing.T) {
	got := BuildLinkURL("https://savecraft.gg", "482913")
	want := "https://savecraft.gg/link/482913"
	if got != want {
		t.Errorf("BuildLinkURL = %q, want %q", got, want)
	}
}

func TestBuildLinkURL_TrailingSlash(t *testing.T) {
	got := BuildLinkURL("https://savecraft.gg/", "482913")
	want := "https://savecraft.gg/link/482913"
	if got != want {
		t.Errorf("BuildLinkURL = %q, want %q", got, want)
	}
}

func TestServer_Handle_ExtendsRoutes(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.Handle("/custom", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	}))

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/custom", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if rec.Body.String() != "ok" {
		t.Errorf("body = %q, want %q", rec.Body.String(), "ok")
	}
}

func TestHandleLogs_ReturnsEntries(t *testing.T) {
	inner := testHandler{}
	rb := NewRingBuffer(10, inner)
	logger := slog.New(rb)

	srv := NewServer("localhost:0", nil)
	srv.SetRingBuffer(rb)

	logger.Info("daemon starting")
	logger.Warn("daemon shutting down")

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/logs", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var resp LogsResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(resp.Entries))
	}
	if resp.Entries[0].Message != "daemon starting" {
		t.Errorf("entries[0].msg = %q, want %q", resp.Entries[0].Message, "daemon starting")
	}
	if resp.Entries[1].Message != "daemon shutting down" {
		t.Errorf("entries[1].msg = %q, want %q", resp.Entries[1].Message, "daemon shutting down")
	}
}

func TestHandleLogs_EmptyBuffer(t *testing.T) {
	rb := NewRingBuffer(10, testHandler{})

	srv := NewServer("localhost:0", nil)
	srv.SetRingBuffer(rb)

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/logs", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var resp LogsResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Entries) != 0 {
		t.Errorf("entries = %d, want 0", len(resp.Entries))
	}
}

func TestHandleLogs_NoBuffer(t *testing.T) {
	srv := NewServer("localhost:0", nil)

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/logs", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestHandleShutdown_CallsCallback(t *testing.T) {
	done := make(chan struct{})
	srv := NewServer("localhost:0", nil)
	srv.SetShutdownFunc(func() { close(done) })

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/shutdown", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var resp OKResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.OK {
		t.Error("ok = false, want true")
	}

	// Shutdown runs in a goroutine so the response can be written first.
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("shutdown callback was not called within 1s")
	}
}

func TestHandleShutdown_NoCallback(t *testing.T) {
	srv := NewServer("localhost:0", nil)

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/shutdown", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestHandleShutdown_WrongMethod(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetShutdownFunc(func() {})

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/shutdown", nil))

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

func TestHandleRestart_CallsCallback(t *testing.T) {
	var called bool
	srv := NewServer("localhost:0", nil)
	srv.SetRestartFunc(func() error {
		called = true
		return nil
	})

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/restart", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var resp OKResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.OK {
		t.Error("ok = false, want true")
	}
	if !called {
		t.Error("restart callback was not called")
	}
}

func TestHandleRestart_Error(t *testing.T) {
	srv := NewServer("localhost:0", slog.New(slog.DiscardHandler))
	srv.SetRestartFunc(func() error {
		return fmt.Errorf("powershell: access denied")
	})

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/restart", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}

	var resp OKResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.OK {
		t.Error("ok = true, want false")
	}
	// Error message should be sanitized, not the raw internal error.
	if resp.Error != "restart failed" {
		t.Errorf("error = %q, want %q", resp.Error, "restart failed")
	}
}

func TestHandleRestart_WrongMethod(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetRestartFunc(func() error { return nil })

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/restart", nil))

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

func TestHandleRestart_NoCallback(t *testing.T) {
	srv := NewServer("localhost:0", nil)

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/restart", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestHandleBoot_WrongMethod(t *testing.T) {
	srv := NewServer("localhost:0", nil)

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/boot", nil))

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

func TestHandleLink_WrongMethod(t *testing.T) {
	srv := NewServer("localhost:0", nil)

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/link", nil))

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

func TestHandleRepair_CallsCallback(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetRepairFunc(func(_ context.Context) (string, string, string, error) {
		return "123456", "https://savecraft.gg/link/123456", "2099-03-03T12:20:00Z", nil
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/repair", nil)
	req.Header.Set("X-Savecraft-Action", "change-account")
	srv.mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var resp LinkResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.LinkCode != "123456" {
		t.Errorf("linkCode = %q, want 123456", resp.LinkCode)
	}
	if resp.LinkURL != "https://savecraft.gg/link/123456" {
		t.Errorf("linkUrl = %q, want https://savecraft.gg/link/123456", resp.LinkURL)
	}
	if resp.ExpiresAt != "2099-03-03T12:20:00Z" {
		t.Errorf("expiresAt = %q, want 2099-03-03T12:20:00Z", resp.ExpiresAt)
	}
}

func TestHandleRepair_Error(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetRepairFunc(func(_ context.Context) (string, string, string, error) {
		return "", "", "", fmt.Errorf("unlink failed")
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/repair", nil)
	req.Header.Set("X-Savecraft-Action", "change-account")
	srv.mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}

	var resp LinkResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Error != "repair failed" {
		t.Errorf("error = %q, want %q", resp.Error, "repair failed")
	}
}

func TestHandleRepair_NoCallback(t *testing.T) {
	srv := NewServer("localhost:0", nil)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/repair", nil)
	req.Header.Set("X-Savecraft-Action", "change-account")
	srv.mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestHandleRepair_WrongMethod(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetRepairFunc(func(_ context.Context) (string, string, string, error) {
		return "123456", "url", "exp", nil
	})

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/repair", nil))

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

func TestHandleUpdatePlugins_Success(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetUpdatePluginsFunc(func(_ context.Context) ([]string, error) {
		return []string{"d2r"}, nil
	})

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/update-plugins", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var resp UpdatePluginsResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Updated) != 1 || resp.Updated[0] != "d2r" {
		t.Errorf("updated = %v, want [d2r]", resp.Updated)
	}
}

func TestHandleUpdatePlugins_NoneUpdated(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetUpdatePluginsFunc(func(_ context.Context) ([]string, error) {
		return nil, nil
	})

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/update-plugins", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var resp UpdatePluginsResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Updated) != 0 {
		t.Errorf("updated = %v, want []", resp.Updated)
	}
}

func TestHandleUpdatePlugins_Error(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetUpdatePluginsFunc(func(_ context.Context) ([]string, error) {
		return nil, fmt.Errorf("manifest fetch failed")
	})

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/update-plugins", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}

	var resp UpdatePluginsResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Error != "plugin update failed" {
		t.Errorf("error = %q, want %q", resp.Error, "plugin update failed")
	}
}

func TestHandleUpdatePlugins_NoCallback(t *testing.T) {
	srv := NewServer("localhost:0", nil)

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/update-plugins", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestHandleUpdatePlugins_WrongMethod(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetUpdatePluginsFunc(func(_ context.Context) ([]string, error) {
		return nil, nil
	})

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/update-plugins", nil))

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

func TestHandleBoot_PendingVersion(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetState(StateRunning)
	srv.SetUpdateStatusFunc(func() (string, string) { return "1.2.3", "" })

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boot", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var resp BootResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.PendingVersion != "1.2.3" {
		t.Errorf("pendingVersion = %q, want %q", resp.PendingVersion, "1.2.3")
	}
}

func TestHandleBoot_NoPendingVersion(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetState(StateRunning)

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boot", nil))

	var resp BootResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.PendingVersion != "" {
		t.Errorf("pendingVersion = %q, want empty", resp.PendingVersion)
	}
}

func TestServer_ConcurrentStateAccess(t *testing.T) {
	srv := NewServer("localhost:0", nil)

	done := make(chan struct{})
	go func() {
		for range 100 {
			srv.SetState(StateRunning)
			srv.SetState(StateRegistering)
			srv.SetRegistered("code", "url", "exp")
			srv.SetError("err")
		}
		close(done)
	}()

	for range 100 {
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boot", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("concurrent /boot returned %d", rec.Code)
		}
	}

	<-done
}

func TestPendingAndExpiredAreNotLinked(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetState(StateRunning)
	check := func() {
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/link", nil))
		if rec.Code != 503 {
			t.Errorf("expected pending 503, got %d", rec.Code)
		}
	}
	check()
	srv.SetRegistered("old", "https://example.invalid/old", time.Now().Add(-time.Hour).Format(time.RFC3339))
	check()
}

func TestConfirmationRetiresCodeAndPreventsAutomaticRepair(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetState(StateRunning)
	ts := httptest.NewServer(srv.mux)
	defer ts.Close()
	c := NewClient(ts.URL)
	check := func(state State, linked bool, status int) {
		t.Helper()
		boot, err := c.Boot(t.Context())
		if err != nil || boot.State != state || boot.Linked != linked {
			t.Fatalf("boot: %+v %v", boot, err)
		}
		resp, code, err := c.Link(t.Context())
		if err != nil || code != status {
			t.Fatalf("link: %d %v", code, err)
		}
		if status != 200 && (resp.LinkCode != "" || resp.LinkURL != "" || resp.ExpiresAt != "") {
			t.Error("stale link data")
		}
	}
	check(StateRunning, false, 503)
	expiry := time.Now().Add(time.Hour).Format(time.RFC3339)
	srv.SetRegistered("123456", "https://example.invalid/123456", expiry)
	check(StateRegistered, false, 200)
	srv.SetLinked()
	srv.SetLinked()
	check(StateRunning, true, 404)
	srv.SetRepairFunc(func(context.Context) (string, string, string, error) {
		srv.SetRegistered("654321", "https://example.invalid/654321", expiry)
		return "654321", "https://example.invalid/654321", expiry, nil
	})
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/repair", nil))
	if rec.Code != 400 {
		t.Error("bare repair request accepted")
	}
	check(StateRunning, true, 404)
	resp, err := c.Repair(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if resp.LinkCode != "654321" || resp.LinkURL != "https://example.invalid/654321" || resp.ExpiresAt != expiry {
		t.Fatalf("unexpected repair response: %+v", resp)
	}
	check(StateRegistered, false, 200)
}

func TestBootReportsDeliveryWithoutChangingLifecycle(t *testing.T) {
	srv := NewServer("localhost:0", nil)
	srv.SetState(StateRunning)
	srv.SetDeliveryStatusFunc(func() string { return "Retrying uploads" })
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boot", nil))
	var resp BootResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp.State != StateRunning || resp.DeliveryStatus != "Retrying uploads" || resp.Error != "" {
		t.Fatalf("boot %+v", resp)
	}
}
