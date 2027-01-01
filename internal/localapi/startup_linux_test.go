package localapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestStartupInvocation(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	t.Setenv("INVOCATION_ID", id)
	api := NewServer("localhost:0", nil)
	check := func(path string, status int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		api.mux.ServeHTTP(rec, req)
		if rec.Code != status || rec.Header().Get("X-Savecraft-Invocation") != id {
			t.Errorf("%s returned %d with headers %v", path, rec.Code, rec.Header())
		}
	}
	api.SetState(StateRunning)
	check("/boot", http.StatusOK)
	check("/link", http.StatusServiceUnavailable)
	api.SetRegistered("ABC", "https://example.invalid/link/ABC", time.Now().Add(time.Hour).Format(time.RFC3339))
	check("/link", http.StatusOK)
	api.SetLinked()
	check("/boot", http.StatusOK)
	check("/link", http.StatusNotFound)
}
