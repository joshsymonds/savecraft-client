package localapi

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestProfileShutdownRouting(t *testing.T) {
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /shutdown", func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	current := httptest.NewServer(legacyReads("first", profileHandler("first", mux)))
	defer current.Close()
	legacy := httptest.NewServer(mux)
	defer legacy.Close()
	for _, tc := range []struct {
		url, profile string
		want         int32
	}{
		{current.URL, "", 0},
		{current.URL, "second", 0},
		{legacy.URL, "first", 0},
		{current.URL, "first", 1},
	} {
		client := NewClient(tc.url)
		if tc.profile != "" {
			client.http.Transport = profileTransport(tc.profile)
		}
		err := client.Shutdown(t.Context())
		if got := calls.Swap(0); got != tc.want || (err == nil) != (tc.want == 1) {
			t.Errorf("shutdown %+v got %d callbacks, err=%v", tc, got, err)
		}
	}
}

func TestProfileLegacyTray(t *testing.T) {
	const app = "legacy-tray-fixture"
	api := NewServer("localhost:0", nil)
	if err := api.BindProfile(app); err != nil {
		t.Fatal(err)
	}
	api.SetRegistered("ABC", "https://example.invalid/link/ABC", time.Now().Add(time.Hour).Format(time.RFC3339))
	if err := api.Start("fixture"); err != nil {
		t.Fatal(err)
	}
	defer api.Shutdown(t.Context())
	client := NewClient("http://" + api.Addr())
	boot, err := client.Boot(t.Context())
	if err != nil || boot.State != StateRegistered {
		t.Fatalf("legacy tray boot: %+v %v", boot, err)
	}
	link, status, err := client.Link(t.Context())
	if err != nil || status != http.StatusOK || link.LinkCode != "ABC" {
		t.Fatalf("legacy tray link: %+v %v", link, err)
	}
}

func TestProfileLegacyReadsRejectExplicitMismatch(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(profileHeader, "other")
		_, _ = w.Write([]byte(`{"state":"registered","linkCode":"ABC","entries":[]}`))
	}))
	defer daemon.Close()
	client := NewClient(daemon.URL)
	client.http.Transport = profileTransport("first")
	if _, err := client.Boot(t.Context()); err == nil {
		t.Error("accepted another profile's boot")
	}
	if _, _, err := client.Link(t.Context()); err == nil {
		t.Error("accepted another profile's link")
	}
	if _, err := client.Logs(t.Context()); err == nil {
		t.Error("accepted another profile's logs")
	}
}
