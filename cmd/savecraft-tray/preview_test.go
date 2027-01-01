package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"

	"fyne.io/systray"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

func TestDiagnosticsTrayEvents(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"entries":[{"level":"INFO","msg":"daemon starting","attrs":{"version":"1.2.3"}}]}`)
	}))
	defer srv.Close()
	var stderr bytes.Buffer
	app := newTrayApp(localapi.NewClient(srv.URL), &stderr)
	app.logger.Error("restart daemon", "error", fmt.Errorf("nested: %w", fmt.Errorf("sct_CANARY")))
	for _, offline := range []bool{false, true} {
		if offline {
			srv.Close()
		}
		var seen string
		err := app.reviewDiagnostics(
			t.Context(),
			func(text string) (bool, error) { seen = text; return false, nil },
			func(string) error { t.Fatal("copied after dismissal"); return nil },
		)
		if err != nil || (!offline && !strings.Contains(seen, "1.2.3")) {
			t.Errorf("daemon preview failed: %v", err)
		}
		for _, output := range []string{stderr.String(), seen} {
			if strings.Contains(output, "CANARY") || !strings.Contains(output, "restart daemon") ||
				!strings.Contains(output, "version="+releaseVersion) ||
				!strings.Contains(output, "recovery=") {
				t.Errorf("unsafe or incomplete tray event: %q", output)
			}
		}
	}
}

func TestDiagnosticsMenuResponsive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		item := func() *systray.MenuItem { return &systray.MenuItem{ClickedCh: make(chan struct{})} }
		app := trayApp{mLinkAccount: item(), mRepair: item(), mRestart: item()}
		preview, update := item(), item()
		calls, checks := 0, 0
		go app.handleClicks(
			ctx,
			preview,
			update,
			item(),
			item(),
			func(ctx context.Context) { calls++; <-ctx.Done() },
			func(ctx context.Context) { checks++; <-ctx.Done() },
		)
		update.ClickedCh <- struct{}{}
		synctest.Wait()
		update.ClickedCh <- struct{}{}
		synctest.Wait()
		if checks != 1 {
			t.Errorf("got %d simultaneous plugin checks", checks)
		}
		preview.ClickedCh <- struct{}{}
		synctest.Wait()
		select {
		case app.mLinkAccount.ClickedCh <- struct{}{}:
		default:
			t.Fatal("blocked menu while preview is open")
		}
		synctest.Wait()
		select {
		case preview.ClickedCh <- struct{}{}:
		default:
		}
		synctest.Wait()
		if calls != 1 {
			t.Errorf("got %d simultaneous reviews", calls)
		}
	})
}
