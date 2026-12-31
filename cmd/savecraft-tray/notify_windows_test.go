//go:build windows

package main

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

func TestNotifyFirstRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		original := dialogFunc
		defer func() { dialogFunc = original }()
		var calls []*localapi.LinkResponse
		dismissed := make(chan struct{})
		dialogFunc = func(link *localapi.LinkResponse, closed <-chan struct{}) (bool, error) {
			calls = append(calls, link)
			<-closed
			<-dismissed
			return false, nil
		}
		app := &trayApp{}
		app.setLink(testLink(""))
		app.maybeNotifyFirstRun()
		synctest.Wait()
		if len(calls) != 0 {
			t.Fatal("unexpected dialog without code")
		}

		first := testLink("ABC-123")
		app.setLink(first)
		app.maybeNotifyFirstRun()
		old := app.pairedCh
		app.setLink(testLink("ABC-123"))
		app.maybeNotifyFirstRun()
		synctest.Wait()
		if len(calls) != 1 || *calls[0] != *first || !app.notifiedFirstRun || old == nil || retired(old) {
			t.Fatal("expected exactly one active dialog with original code and URL")
		}

		second := testLink("DEF-456")
		app.setLink(second)
		app.maybeNotifyFirstRun()
		synctest.Wait()
		if !retired(old) || len(calls) != 1 {
			t.Fatal("replacement overlapped previous window")
		}
		close(dismissed)
		synctest.Wait()
		if len(calls) != 2 || *calls[1] != *second {
			t.Fatal("missing or mixed replacement details")
		}
		current := app.pairedCh
		app.setLink(nil)
		app.setLink(nil)
		synctest.Wait()
		if app.link.Load() != nil || app.notifiedFirstRun || !retired(current) {
			t.Fatal("retained pairing details after confirmation")
		}
	})
}

func TestExpiredDialogNeverStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		original := dialogFunc
		defer func() { dialogFunc = original }()
		dialogFunc = func(*localapi.LinkResponse, <-chan struct{}) (bool, error) {
			t.Error("opened retired window")
			return false, nil
		}
		app := &trayApp{}
		app.dialog = make(chan struct{}, 1)
		app.dialog <- struct{}{}
		app.setLink(testLink("ABC-123"))
		app.maybeNotifyFirstRun()
		app.pairedMu.Lock()
		closed := app.pairedCh
		app.pairedMu.Unlock()
		time.Sleep(time.Minute)
		<-app.dialog
		synctest.Wait()
		if !retired(closed) {
			t.Fatal("expired dialog still active")
		}
	})
}
