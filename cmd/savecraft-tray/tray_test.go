package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"fyne.io/systray"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

func TestTrayDeliveryTitle(t *testing.T) {
	var b bootStatus
	for _, warning := range []string{
		"Retrying uploads",
		"Uploads pending",
		"Upload failed — check plugin output and save size",
		"Offline — waiting to reconnect",
	} {
		b.DeliveryStatus = warning
		b.State = localapi.StateRegistered
		if got := stateTitle(b, false); got != warning+" — Waiting for link code" {
			t.Fatal(got)
		}
		if got := stateTitle(b, true); got != warning+" — Ready to link — click Link Account" {
			t.Fatal(got)
		}
		b.State = localapi.StateRunning
		if got := stateTitle(b, false); got != warning+" — waiting for account confirmation" || b.confirmed() {
			t.Fatal(got)
		}
		b.Linked = true
		if got := stateTitle(b, false); got != warning {
			t.Fatal(got)
		}
		b.Linked = false
	}
	b.DeliveryStatus = "Connected"
	b.State = localapi.StateRegistered
	if got := stateTitle(b, true); got != "Ready to link — click Link Account" {
		t.Fatal(got)
	}
	b.State = localapi.StateRunning
	if got := stateTitle(b, false); got != "Waiting for account confirmation" {
		t.Fatal(got)
	}
}

func TestClosePairedChClosesChannel(t *testing.T) {
	app := &trayApp{}
	ch := make(chan struct{})
	app.pairedCh = ch

	app.closePairedCh()

	// Channel should be closed — receiving should succeed immediately.
	select {
	case <-ch:
		// expected
	default:
		t.Fatal("pairedCh should be closed after closePairedCh")
	}

	if app.pairedCh != nil {
		t.Fatal("pairedCh field should be nil after closePairedCh")
	}
}

func TestClosePairedChIdempotent(_ *testing.T) {
	app := &trayApp{}
	app.pairedCh = make(chan struct{})

	app.closePairedCh()
	// Second call must not panic.
	app.closePairedCh()
}

func TestClosePairedChNilSafe(_ *testing.T) {
	app := &trayApp{}
	// pairedCh is nil by default — must not panic.
	app.closePairedCh()
}

func TestLinkedTitleDoesNotClaimConnectivity(t *testing.T) {
	boot := bootStatus{State: localapi.StateRunning, Linked: true}
	if got := stateTitle(boot, false); got != "Account linked" {
		t.Errorf("linked without live connection evidence: %q", got)
	}
	boot.Linked = false
	if got := stateTitle(boot, false); got != "Waiting for account confirmation" {
		t.Errorf("pending: %q", got)
	}
}

func TestRepairRechecksConfirmation(t *testing.T) {
	var repairs atomic.Int32
	var linked atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/boot":
			fmt.Fprintf(w, `{"state":"running","linked":%t}`, linked.Load())
		case "/repair":
			repairs.Add(1)
			fmt.Fprint(w, `{}`)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer srv.Close()
	app := &trayApp{client: localapi.NewClient(srv.URL)}
	app.confirmed = true
	app.doRepair(t.Context())
	if repairs.Load() != 0 {
		t.Error("stale click posted repair while confirmation pending")
	}
	linked.Store(true)
	app.confirmed = true
	app.doRepair(t.Context())
	app.doRepair(t.Context())
	if repairs.Load() != 1 {
		t.Error("expected one confirmed account change")
	}
}

func testLink(code string) *localapi.LinkResponse {
	return &localapi.LinkResponse{
		LinkCode:  code,
		LinkURL:   "http://localhost/link/" + code,
		ExpiresAt: time.Now().Add(time.Minute).Format(time.RFC3339Nano),
	}
}

func TestLinkClickRevalidatesDisplayedOffer(t *testing.T) {
	shown := testLink("ABC")
	app := &trayApp{}
	app.setLink(shown)
	var opens []string
	open := func(url string) error { opens = append(opens, url); return nil }
	for _, tc := range []struct {
		status     int
		link       *localapi.LinkResponse
		invalidate bool
	}{
		{404, shown, false},
		{200, testLink("DEF"), false},
		{200, shown, true},
		{200, shown, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/link" {
				t.Error(r.URL.Path)
			}
			if tc.invalidate {
				app.setLink(nil)
			}
			w.WriteHeader(tc.status)
			if err := json.NewEncoder(w).Encode(tc.link); err != nil {
				t.Error(err)
			}
		}))
		app.client = localapi.NewClient(srv.URL)
		app.setLink(shown)
		app.openLink(shown, open)
		srv.Close()
		wantOpen := tc.status == 200 && tc.link == shown && !tc.invalidate
		if (len(opens) > 0) != wantOpen || (app.link.Load() != nil) != wantOpen {
			t.Fatalf("%+v opened %v", tc, opens)
		}
	}
	if len(opens) != 1 || opens[0] != shown.LinkURL {
		t.Fatalf("opened %v", opens)
	}
}

func TestTrayCheckMenu(t *testing.T) {
	b := bootStatus{
		State:          localapi.StateRunning,
		DeliveryStatus: "Uploads pending",
		UpdateFailure:  "tray check failed. private-path",
	}
	for _, version := range []string{"", "2"} {
		b.PendingVersion = version
		title, action := updateTitles(b, stateTitle(b, false))
		if title != "Uploads pending — waiting for account confirmation — Tray update failed" ||
			action != "Retry Tray Update and Restart" {
			t.Fatalf("status %q, action %q", title, action)
		}
	}
	b.UpdateFailure = ""
	if _, action := updateTitles(b, stateTitle(b, false)); action != "Upgrade to v2" {
		t.Fatal(action)
	}
	b.PendingVersion = ""
	base := stateTitle(b, false)
	if title, action := updateTitles(b, base); title != base || action != "Restart Daemon" {
		t.Fatal(title, action)
	}
}

func TestLinkPollUsesOneSnapshot(t *testing.T) {
	offer := testLink("ABC")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/link" || calls.Add(1) != 1 {
			http.Error(w, "poll budget exhausted", http.StatusGatewayTimeout)
			return
		}
		if err := json.NewEncoder(w).Encode(offer); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	app := trayApp{client: localapi.NewClient(srv.URL)}
	if !app.updateLinkAccount(t.Context()) || app.link.Load() == nil || *app.link.Load() != *offer ||
		calls.Load() != 1 {
		t.Fatalf("offer %v after %d requests", app.link.Load(), calls.Load())
	}
}

func TestRepairLeavesControlsAndPollingResponsive(t *testing.T) {
	repair := make(chan struct{}, 1)
	release := make(chan struct{})
	boots, restarted, reviewed := make(chan struct{}, 4), make(chan struct{}, 1), make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/boot":
			boots <- struct{}{}
			fmt.Fprint(w, `{"state":"running","linked":true}`)
		case "/repair":
			repair <- struct{}{}
			<-release
			fmt.Fprint(w, `{}`)
		case "/restart":
			restarted <- struct{}{}
			fmt.Fprint(w, `{"ok":true}`)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer srv.Close()
	defer close(release)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	item := func() *systray.MenuItem { return systray.AddMenuItem("test", "") }
	preview := item()
	app := trayApp{
		client:       localapi.NewClient(srv.URL),
		mLinkAccount: item(),
		mRepair:      item(),
		mRestart:     item(),
		confirmed:    true,
	}
	go app.handleClicks(ctx, preview, item(), item(), item(), func(context.Context) { reviewed <- struct{}{} }, nil)
	wait := func(name string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatalf("%s blocked during repair", name)
		}
	}
	app.mRepair.ClickedCh <- struct{}{}
	wait("confirmation", boots)
	wait("repair", repair)
	go app.pollState(ctx, item())
	select {
	case preview.ClickedCh <- struct{}{}:
		wait("preview", reviewed)
	case <-time.After(time.Second):
		t.Error("preview click blocked during repair")
	}
	wait("boot poll", boots)
	select {
	case app.mRestart.ClickedCh <- struct{}{}:
		wait("restart", restarted)
	case <-time.After(time.Second):
		t.Fatal("restart click blocked during repair")
	}
	app.statusMu.Lock()
	defer app.statusMu.Unlock()
	if app.confirmed {
		t.Error("overlapping poll re-enabled re-pair")
	}
}

func TestRepairPollStartedBeforeChangeCannotRestoreConfirmation(t *testing.T) {
	started := make(chan struct{})
	resume := make(chan struct{})
	var probes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/boot":
			if probes.Add(1) == 1 {
				close(started)
				select {
				case <-resume:
				case <-r.Context().Done():
					return
				}
			}
			fmt.Fprint(w, `{"state":"running","linked":true}`)
		case "/repair":
			fmt.Fprint(w, `{}`)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer srv.Close()
	app := trayApp{client: localapi.NewClient(srv.URL), mRepair: systray.AddMenuItem("test", ""), confirmed: true}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if boot, err := app.pollBoot(t.Context()); err != nil || !boot.ready() || boot.confirmed() {
			t.Errorf("stale poll: %+v, %v", boot, err)
		}
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("boot poll did not start")
	}
	app.doRepair(t.Context())
	close(resume)
	<-done
	if app.confirmed {
		t.Error("stale poll restored re-pair")
	}
	if _, err := app.pollBoot(t.Context()); err != nil || !app.confirmed {
		t.Error("fresh confirmation did not restore re-pair")
	}
}
