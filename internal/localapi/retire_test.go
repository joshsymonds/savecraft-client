package localapi

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRetireAfterDaemonTurnover(t *testing.T) {
	previous := NewServer("", nil)
	previous.SetState(StateRunning)
	previous.SetGeneration("A")
	current := NewServer("", nil)
	current.SetState(StateRunning)
	current.SetGeneration("B")
	stopped := make(chan struct{}, 1)
	current.SetShutdownFunc(func() { stopped <- struct{}{} })
	// Keep the same listening address and profile across the two requests.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/boot" {
			w.Header().Set("Connection", "close")
			previous.mux.ServeHTTP(w, r)
			return
		}
		current.mux.ServeHTTP(w, r)
	})
	api := httptest.NewServer(profileHandler("fixture", handler))
	defer api.Close()
	client := NewClient(api.URL)
	client.http.Transport = profileTransport("fixture")
	boot, err := client.Boot(t.Context())
	if err != nil || boot.Generation != "A" {
		t.Fatal("failed to observe previous registration", err)
	}
	if err := client.Retire(t.Context(), boot.Generation); !errors.Is(err, ErrRegistrationChanged) {
		t.Fatalf("replacement did not reject stale shutdown: %v", err)
	}
	if len(stopped) != 0 {
		t.Fatal("stopped replacement")
	}
	if err := client.Retire(t.Context(), "B"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("matching retirement did not reach daemon")
	}
}

func TestRetireGenerationlessDaemon(t *testing.T) {
	daemon := NewServer("", nil)
	daemon.SetShutdownFunc(func() {})
	api := httptest.NewServer(daemon.mux)
	defer api.Close()
	client := NewClient(api.URL)
	for _, state := range []State{StateStarting, StateRegistering} {
		daemon.SetState(state)
		if err := client.Retire(t.Context(), ""); !errors.Is(err, ErrRegistrationChanged) {
			t.Fatalf("retired unidentified %s process: %v", state, err)
		}
	}
	daemon.SetState(StateRunning)
	if err := client.Retire(t.Context(), ""); err != nil {
		t.Fatal("could not retire running pre-generation profile", err)
	}
}
