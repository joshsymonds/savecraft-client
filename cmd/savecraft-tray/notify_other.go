//go:build !windows

package main

import (
	"log/slog"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

// notifyFirstRun fires a native toast notification on non-Windows platforms.
func (a *trayApp) notifyFirstRun(link *localapi.LinkResponse) {
	if err := toastFunc(
		"Savecraft installed!",
		"Open Link Account in the Savecraft tray to connect.",
		link.LinkURL,
	); err != nil {
		a.logger.Error("toast notification", slog.Any("error", err))
	}
}
