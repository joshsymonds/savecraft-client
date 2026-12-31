package main

import "testing"

func assertFirstRunSkipped(t *testing.T, app *trayApp) {
	t.Helper()

	var calls int
	original := toastFunc
	toastFunc = func(_, _, _ string) error {
		calls++
		return nil
	}
	defer func() { toastFunc = original }()

	// Block native Windows dialogs even on regression. Retiring the offer
	// releases any queued dialog without displaying it.
	app.dialog = make(chan struct{})
	defer app.setLink(nil)

	notified, notice := app.notifiedFirstRun, app.lastNotice
	app.maybeNotifyFirstRun()

	if calls != 0 {
		t.Errorf("expected 0 toast calls, got %d", calls)
	}
	// Both platforms record the notice before dispatching the toast or dialog.
	if app.lastNotice != notice || app.pairedCh != nil {
		t.Error("unexpected first-run notification scheduled")
	}
	if app.notifiedFirstRun != notified {
		t.Errorf("notifiedFirstRun changed from %t to %t", notified, app.notifiedFirstRun)
	}
}

func TestToastSkipsWhenNoURL(t *testing.T) {
	t.Run("no offer", func(t *testing.T) {
		assertFirstRunSkipped(t, &trayApp{})
	})

	t.Run("empty URL", func(t *testing.T) {
		link := testLink("ABC123")
		link.LinkURL = ""
		app := &trayApp{}
		app.link.Store(link)
		assertFirstRunSkipped(t, app)
	})
}

func TestToastSkipsWhenAlreadyNotified(t *testing.T) {
	app := &trayApp{notifiedFirstRun: true}
	app.link.Store(testLink("ABC123"))
	assertFirstRunSkipped(t, app)
}
