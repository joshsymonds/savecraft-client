//go:build !windows

package main

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestNotifyFirstRunFiresOncePerLifetime(t *testing.T) {
	var calls []string

	original := toastFunc
	toastFunc = func(_, _, clickURL string) error {
		calls = append(calls, clickURL)
		return nil
	}
	t.Cleanup(func() { toastFunc = original })

	app := &trayApp{}
	link := testLink("ABC123")
	url := link.LinkURL
	app.setLink(link)
	defer app.setLink(nil)

	// First call should fire the toast.
	app.maybeNotifyFirstRun()

	if len(calls) != 1 {
		t.Fatalf("expected 1 toast call, got %d", len(calls))
	}

	if calls[0] != url {
		t.Errorf("expected URL %q, got %q", url, calls[0])
	}

	if !app.notifiedFirstRun {
		t.Error("notifiedFirstRun should be true after first notification")
	}

	// pairedCh must be created so closePairedCh can signal the dialog.
	if app.pairedCh == nil {
		t.Error("pairedCh should be non-nil after maybeNotifyFirstRun")
	}

	// Second call should NOT fire the toast.
	app.maybeNotifyFirstRun()

	if len(calls) != 1 {
		t.Fatalf("expected still 1 toast call after second invocation, got %d", len(calls))
	}
}

func TestExpiryBetweenPolls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		original := toastFunc
		defer func() { toastFunc = original }()
		toastFunc = func(_, _, _ string) error { return nil }
		app := &trayApp{}
		app.setLink(testLink("ABC"))
		app.maybeNotifyFirstRun()
		app.pairedMu.Lock()
		ch := app.pairedCh
		app.pairedMu.Unlock()
		time.Sleep(time.Minute)
		synctest.Wait()
		select {
		case <-ch:
		default:
			t.Error("expiry did not retire notification")
		}
		if app.link.Load() != nil {
			t.Error("retained expired link")
		}
	})
}

func TestOneNotificationAcrossPollFailure(t *testing.T) {
	original := toastFunc
	defer func() { toastFunc = original }()
	calls := 0
	toastFunc = func(string, string, string) error { calls++; return nil }
	app := &trayApp{}
	defer app.setLink(nil)
	first := testLink("ABC")
	app.setLink(first)
	app.maybeNotifyFirstRun()
	app.setLink(nil)
	same := *first
	app.setLink(&same)
	app.maybeNotifyFirstRun()
	if calls != 1 || app.link.Load() == nil {
		t.Fatalf("got %d notifications after reconnect", calls)
	}
	app.setLink(testLink("DEF"))
	app.maybeNotifyFirstRun()
	if calls != 2 {
		t.Fatal("did not notify on a genuinely new offer")
	}
}
