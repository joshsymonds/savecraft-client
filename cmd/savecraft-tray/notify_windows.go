//go:build windows

package main

import (
	"log/slog"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

var dialogFunc = showPairingDialog //nolint:gochecknoglobals // test injection point

func retired(closed <-chan struct{}) bool {
	select {
	case <-closed:
		return true
	default:
		return false
	}
}

func activeOffer(link *localapi.LinkResponse, closed <-chan struct{}) bool {
	return !retired(closed) && validLink(link.LinkCode, link.LinkURL, link.ExpiresAt, time.Now())
}

// Wait off the polling thread until the previous native window has actually
// exited its message loop. Skip any queued offer that retired while waiting.
func (a *trayApp) notifyFirstRun(link *localapi.LinkResponse) {
	closed, dialog, toast := a.pairedCh, dialogFunc, toastFunc
	go func() {
		select {
		case a.dialog <- struct{}{}:
			defer func() { <-a.dialog }()
		case <-closed:
			return
		}
		if !activeOffer(link, closed) {
			return
		}
		clicked, err := dialog(link, closed)
		if !activeOffer(link, closed) {
			return
		}
		if err != nil {
			a.logger.Error("pairing dialog", slog.Any("error", err))
			if toastErr := toast(
				"Savecraft installed!",
				"Open Link Account in the Savecraft tray to connect.",
				"",
			); toastErr != nil {
				a.logger.Error("toast fallback", slog.Any("error", toastErr))
			}
		} else if clicked {
			a.openLink(link, openBrowser)
		}
	}()
}
