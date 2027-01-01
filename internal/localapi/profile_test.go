package localapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBootDoesNotFollowRedirect(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("contacted unrelated daemon")
		_, _ = w.Write([]byte(`{"state":"running","linked":true}`))
	}))
	defer other.Close()
	srv := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusFound))
	defer srv.Close()
	if _, err := NewClient(srv.URL).Boot(t.Context()); err == nil {
		t.Fatal("accepted redirected boot")
	}
}

func TestProfileMismatch(t *testing.T) {
	var called atomic.Bool
	daemon := httptest.NewServer(profileHandler("first", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repair" {
			called.Store(true)
		}
		_, _ = w.Write([]byte(`{"state":"running","linked":true}`))
	})))
	defer daemon.Close()
	c := NewClient(daemon.URL)
	c.http.Transport = profileTransport("second")
	if _, err := c.Boot(t.Context()); err == nil {
		t.Fatal("accepted another user's daemon")
	}
	if _, err := c.Repair(t.Context()); err == nil || called.Load() {
		t.Fatal("repaired another user's daemon")
	}
	c.http.Transport = profileTransport("first")
	if b, err := c.Boot(t.Context()); err != nil || !b.Linked {
		t.Fatal("same profile was rejected")
	}
	if _, err := c.Repair(t.Context()); err != nil || !called.Load() {
		t.Fatal("repair did not reach the matching profile", err)
	}
}

func TestProfileRepairSkipsLegacyListener(t *testing.T) {
	// A legacy daemon ignores extra headers and will unlink on any POST /repair.
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/repair" {
			t.Error("account change reached legacy listener")
		}
		_, _ = w.Write([]byte(`{"state":"running","linked":true}`))
	}))
	defer legacy.Close()
	client := NewClient(legacy.URL)
	client.http.Transport = profileTransport("other")
	if _, err := client.Repair(t.Context()); err == nil {
		t.Fatal("accepted legacy daemon")
	}
}

func TestProfilePairingRequiresMatch(t *testing.T) {
	api := NewServer("localhost:0", nil)
	api.SetRegistered("ABC", "https://example.invalid/link/ABC", time.Now().Add(time.Hour).Format(time.RFC3339))
	handler := profileHandler("first", api.mux)
	// Inspect rejections before profileTransport can discard a response with a different profile.
	for _, profile := range []string{"", "second"} {
		for _, path := range []string{"/boot", "/link"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			if profile != "" {
				req.Header.Set(profileHeader, profile)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusConflict || strings.Contains(rec.Body.String(), "ABC") {
				t.Errorf("GET %s for profile %q: want 409 without pairing offer, got %d %q",
					path, profile, rec.Code, rec.Body.String())
			}
		}
	}

	srv := httptest.NewServer(handler)
	defer srv.Close()

	client := NewClient(srv.URL)
	for _, profile := range []string{"", "second", "first"} {
		if profile != "" {
			client.http.Transport = profileTransport(profile)
		}
		boot, bootErr := client.Boot(t.Context())
		link, status, linkErr := client.Link(t.Context())
		if profile == "first" {
			if bootErr != nil || boot.State != StateRegistered || linkErr != nil || status != http.StatusOK ||
				link.LinkCode != "ABC" {
				t.Fatalf("matching profile missed offer: %v %v %v %v", boot, bootErr, link, linkErr)
			}
		} else if bootErr == nil || status == http.StatusOK || (link != nil && link.LinkCode != "") {
			t.Errorf("profile %q received pairing data: boot=%v link=%v", profile, boot, link)
		}
	}
}

func TestProfileControlsRequireMatchBeforeDispatch(t *testing.T) {
	var updates, restarts atomic.Int32
	api := NewServer("localhost:0", nil)
	api.SetUpdatePluginsFunc(func(context.Context) ([]string, error) {
		updates.Add(1)
		return []string{"echo"}, nil
	})
	api.SetRestartFunc(func() error {
		restarts.Add(1)
		return nil
	})
	legacy := httptest.NewServer(api.mux)
	defer legacy.Close()
	current := httptest.NewServer(profileHandler("first", api.mux))
	defer current.Close()

	for _, tc := range []struct {
		url, profile string
		want         int32
	}{
		{legacy.URL, "second", 0},
		{current.URL, "second", 0},
		{current.URL, "", 0},
		{current.URL, "first", 1},
	} {
		client := NewClient(tc.url)
		if tc.profile != "" {
			client.http.Transport = profileTransport(tc.profile)
		}
		_, updateErr := client.UpdatePlugins(t.Context())
		restartErr := client.Restart(t.Context())
		if updates.Swap(0) != tc.want || (updateErr == nil) != (tc.want == 1) {
			t.Errorf("unexpected update dispatch for %+v: %v", tc, updateErr)
		}
		if restarts.Swap(0) != tc.want || (restartErr == nil) != (tc.want == 1) {
			t.Errorf("unexpected restart dispatch for %+v: %v", tc, restartErr)
		}
	}
}
