package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fyne.io/systray"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

const titleConnected = "Connected"

const titleConfirmAccount = "Waiting for account confirmation"

const pollInterval = 3 * time.Second

// toastFunc is the function used to show toast notifications.
// Replaced in tests to avoid shell dependencies.
var toastFunc = showToast //nolint:gochecknoglobals // test injection point

// trayApp holds the tray application state.
type trayApp struct {
	reportBoot  func(bootStatus)
	client      *localapi.Client
	diagnostics *localapi.RingBuffer
	frontendURL string
	logger      *slog.Logger
	cancel      context.CancelFunc
	sup         *supervisor

	mLinkAccount *systray.MenuItem
	link         atomic.Pointer[localapi.LinkResponse]
	// Only a poll started after the last repair may restore Re-pair.
	statusMu         sync.Mutex
	confirmed        bool
	repairing        bool
	repairGeneration uint64

	// Re-pair menu item — visible only in StateRunning.
	mRepair *systray.MenuItem

	// Restart/upgrade menu item — text changes when an update is pending.
	mRestart *systray.MenuItem

	// Keep the last check visible across daemon status polls.
	mPluginResult *systray.MenuItem

	// Notify once per distinct code. Invalidate the old dialog before
	// publishing a replacement or leaving the registered state.
	notifiedFirstRun bool
	lastNotice       [sha256.Size]byte
	pairedMu         sync.Mutex
	pairedCh         chan struct{}
	expiry           *time.Timer
	dialog           chan struct{}
}

func (a *trayApp) onReady(publish func() bool) {
	ctx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel

	systray.SetIcon(iconBytes)
	systray.SetTooltip("Savecraft")

	mStatus := systray.AddMenuItem("Starting...", "Daemon status")
	mStatus.Disable()

	a.mLinkAccount = systray.AddMenuItem("Link Account", "Link this source to your savecraft.gg account")
	a.mLinkAccount.Hide()

	a.mRepair = systray.AddMenuItem("Re-pair", "Re-pair this source with a different account")
	a.mRepair.Hide()

	systray.AddSeparator()

	mCopyLogs := systray.AddMenuItem("Preview Diagnostics", "Review sanitized tray and daemon events before copying")
	a.mRestart = systray.AddMenuItem("Restart Daemon", "Restart the daemon process")
	a.mPluginResult = systray.AddMenuItem("Checking plugins...", "Last plugin update check")
	a.mPluginResult.Disable()
	a.mPluginResult.Hide()
	mUpdatePlugins := systray.AddMenuItem("Check for Plugin Updates", "Download the latest plugin versions")

	systray.AddSeparator()

	mDashboard := systray.AddMenuItem("Open Dashboard", "Open the Savecraft dashboard in your browser")

	systray.AddSeparator()

	mQuit := systray.AddMenuItem("Quit", "Close the tray app")

	// CLI link flags can be stale after delayed startup. Use the immediate
	// boot/link poll as the sole authority for displaying a code.
	if !publish() {
		systray.Quit()
		return
	}

	// Handle menu clicks.
	go a.handleClicks(ctx, mCopyLogs, mUpdatePlugins, mDashboard, mQuit, a.doCopyLogs, a.showPluginUpdates)

	// Poll daemon state.
	go a.pollState(ctx, mStatus)
}

func (a *trayApp) onExit() {
	if a.cancel != nil {
		a.cancel()
	}
}

func (a *trayApp) handleClicks(
	ctx context.Context,
	mCopyLogs, mUpdatePlugins, mDashboard, mQuit *systray.MenuItem,
	review, check func(context.Context),
) {
	var reviewing, checking atomic.Bool
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.mLinkAccount.ClickedCh:
			a.openLink(a.link.Load(), openBrowser)
		case <-a.mRepair.ClickedCh:
			go a.doRepair(ctx)
		case <-mCopyLogs.ClickedCh:
			// The dialog can stay open indefinitely. Keep other actions available
			// and allow only one approved snapshot to own the clipboard at a time.
			if reviewing.CompareAndSwap(false, true) {
				go func() {
					defer reviewing.Store(false)
					review(ctx)
				}()
			}
		case <-mUpdatePlugins.ClickedCh:
			if checking.CompareAndSwap(false, true) {
				go func() {
					defer checking.Store(false)
					check(ctx)
				}()
			}
		case <-mDashboard.ClickedCh:
			if err := openBrowser(a.frontendURL); err != nil {
				a.logger.ErrorContext(ctx, "open dashboard", slog.Any("error", err))
			}
		case <-mQuit.ClickedCh:
			systray.Quit()

			return
		}
	}
}

func (a *trayApp) pollState(ctx context.Context, mStatus *systray.MenuItem) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	// Poll immediately on start, then on each tick.
	a.updateStatus(mStatus)

	for {
		select {
		case <-ctx.Done():
			return
		case <-a.mRestart.ClickedCh:
			// Keep supervisor state on the polling goroutine.
			if a.sup != nil && a.sup.exhausted() {
				a.sup.reset()
				a.mRestart.SetTitle("Restart Daemon")
				a.updateStatus(mStatus)
			} else {
				a.doRestart()
			}
		case <-ticker.C:
			a.updateStatus(mStatus)
		}
	}
}

func (a *trayApp) pollBoot(ctx context.Context) (bootStatus, error) {
	a.statusMu.Lock()
	generation := a.repairGeneration
	a.statusMu.Unlock()

	resp, err := readBoot(ctx, a.client)
	a.statusMu.Lock()
	defer a.statusMu.Unlock()
	// A poll can overlap the entire account change. Keep health and
	// delivery information but discard confirmation from the old account.
	if a.repairing || generation != a.repairGeneration {
		resp.Linked = false
	}
	a.confirmed = err == nil && resp.confirmed()
	if a.confirmed {
		a.mRepair.Show()
	} else {
		a.mRepair.Hide()
	}
	return resp, err
}

func (a *trayApp) updateStatus(mStatus *systray.MenuItem) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	resp, err := a.pollBoot(ctx)
	if err == nil && resp.ready() && a.reportBoot != nil {
		a.reportBoot(resp)
	}
	if a.sup != nil {
		if err == nil && resp.ready() {
			a.sup.onDaemonReachable()
		} else {
			a.sup.onDaemonUnreachable()
		}
		if a.sup.exhausted() {
			a.setLink(nil)
			mStatus.SetTitle("Daemon unavailable — retry or repair Savecraft")
			a.mRestart.SetTitle("Retry Daemon Startup")
			systray.SetTooltip("Savecraft — check connection and repair installation")
			return
		}
	}
	if err != nil {
		a.setLink(nil)

		if a.sup != nil && a.sup.restarting() {
			mStatus.SetTitle("Starting...")
			mStatus.SetTooltip("Restarting daemon")
			systray.SetTooltip("Savecraft — starting")
		} else {
			mStatus.SetTitle("Offline")
			mStatus.SetTooltip("Cannot reach daemon at localhost")
			systray.SetTooltip("Savecraft — offline")
		}

		return
	}

	hasLink := resp.State == localapi.StateRegistered && a.updateLinkAccount(ctx)
	if hasLink {
		a.maybeNotifyFirstRun()
	} else {
		a.setLink(nil)
		if resp.confirmed() {
			a.lastNotice = [sha256.Size]byte{}
		}
	}

	title, restart := updateTitles(resp, stateTitle(resp, hasLink))
	a.mRestart.SetTitle(restart)
	mStatus.SetTitle(title)

	if resp.Error != "" {
		mStatus.SetTooltip("Check daemon configuration and network access.")
	} else {
		mStatus.SetTooltip("")
	}

	systray.SetTooltip("Savecraft — " + title)
}

func (a *trayApp) currentLink(ctx context.Context) *localapi.LinkResponse {
	link, status, err := a.client.Link(ctx)
	if err != nil || status != http.StatusOK || !validLink(link.LinkCode, link.LinkURL, link.ExpiresAt, time.Now()) {
		return nil
	}
	return link
}

// Both the menu and WebView must act on exactly the offer the user saw.
// The daemon can retire it between polls, or while the request is in flight.
func (a *trayApp) openLink(shown *localapi.LinkResponse, open func(string) error) {
	if shown == nil || a.link.Load() != shown {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	current := a.currentLink(ctx)
	a.pairedMu.Lock()
	defer a.pairedMu.Unlock()
	if a.link.Load() != shown {
		return
	}
	if current == nil || *current != *shown || !validLink(shown.LinkCode, shown.LinkURL, shown.ExpiresAt, time.Now()) {
		a.retireLink()
		return
	}
	if err := open(shown.LinkURL); err != nil {
		a.logger.Error("open link", slog.Any("error", err))
	}
}

func (a *trayApp) updateLinkAccount(ctx context.Context) bool {
	link := a.currentLink(ctx)
	if link == nil {
		return false
	}
	// Both browser entry points revalidate the displayed offer in openLink.
	a.setLink(link)
	return true
}

func (a *trayApp) setLink(next *localapi.LinkResponse) {
	a.pairedMu.Lock()
	defer a.pairedMu.Unlock()
	if prev := a.link.Load(); prev != nil && next != nil && *prev == *next {
		return
	}
	a.retireLink()
	a.link.Store(next)
	if next != nil && a.mLinkAccount != nil {
		a.mLinkAccount.Show()
	}
}

func (a *trayApp) maybeNotifyFirstRun() {
	a.pairedMu.Lock()
	defer a.pairedMu.Unlock()
	link := a.link.Load()
	if a.notifiedFirstRun || link == nil {
		return
	}
	if !validLink(link.LinkCode, link.LinkURL, link.ExpiresAt, time.Now()) {
		a.retireLink()
		return
	}

	if a.dialog == nil {
		a.dialog = make(chan struct{}, 1)
	}
	a.pairedCh = make(chan struct{})
	a.notifiedFirstRun = true
	until, _ := time.Parse(time.RFC3339, link.ExpiresAt)
	a.expiry = time.AfterFunc(time.Until(until), func() {
		a.pairedMu.Lock()
		defer a.pairedMu.Unlock()
		if a.link.Load() == link {
			a.retireLink()
		}
	})
	// Hide inaccessible offers immediately, but avoid a second topmost
	// window when a transient API failure clears and restores this offer.
	notice := sha256.Sum256([]byte(link.LinkURL + "\x00" + link.LinkCode))
	if a.lastNotice != notice {
		a.lastNotice = notice
		a.notifyFirstRun(link)
	}
}

// retireLink requires pairedMu. A stopped timer may already be waiting for
// that lock, so its callback also checks the original snapshot identity.
func (a *trayApp) retireLink() {
	prev := a.link.Swap(nil)
	if a.expiry != nil {
		a.expiry.Stop()
		a.expiry = nil
	}
	a.closePairedCh()
	a.notifiedFirstRun = false
	if prev != nil && a.mLinkAccount != nil {
		a.mLinkAccount.Hide()
	}
}

func (a *trayApp) closePairedCh() {
	if a.pairedCh != nil {
		close(a.pairedCh)
		a.pairedCh = nil
	}
}

// Preserve delivery and account warnings. Keep arbitrary error details out
// of the menu and tooltip, including when polling an older daemon.
func updateTitles(resp bootStatus, title string) (string, string) {
	action := "Restart Daemon"
	switch {
	case strings.Contains(resp.UpdateFailure, "daemon failed") && strings.Contains(resp.UpdateFailure, "tray"):
		return title + " — Daemon and tray updates failed", "Retry Both Updates and Restart"
	case strings.Contains(resp.UpdateFailure, "tray"):
		return title + " — Tray update failed", "Retry Tray Update and Restart"
	case resp.UpdateFailure != "":
		title += " — Update failed"
		if resp.PendingVersion != "" {
			action = "Retry Update and Restart"
		}
	case resp.PendingVersion != "":
		action = fmt.Sprintf("Upgrade to v%s", resp.PendingVersion)
	}
	return title, action
}

func stateTitle(resp bootStatus, hasLink bool) string {
	switch resp.State {
	case localapi.StateStarting:
		return "Starting..."
	case localapi.StateRegistering:
		return "Connecting..."
	case localapi.StateRegistered:
		title := "Waiting for link code"
		if hasLink {
			title = "Ready to link — click Link Account"
		}
		if resp.DeliveryStatus != "" && resp.DeliveryStatus != titleConnected {
			return resp.DeliveryStatus + " — " + title
		}
		return title
	case localapi.StateRunning:
		if !resp.confirmed() {
			if resp.DeliveryStatus != "" && resp.DeliveryStatus != titleConnected {
				return resp.DeliveryStatus + " — waiting for account confirmation"
			}
			return titleConfirmAccount
		}
		if resp.DeliveryStatus != "" {
			return resp.DeliveryStatus
		}
		return "Account linked"
	case localapi.StateError:
		return "Error"
	default:
		return "Unknown state"
	}
}

func (a *trayApp) doCopyLogs(ctx context.Context) {
	preview := func(text string) (bool, error) { return previewDiagnostics(ctx, text) }
	if err := a.reviewDiagnostics(ctx, preview, copyToClipboard); err != nil && ctx.Err() == nil {
		systray.SetTooltip("Savecraft — could not preview or copy diagnostics. Check daemon and desktop tools.")
	}
}

// Keep a single snapshot across review and copy. A failed preview, dismissal
// or cancellation must leave the existing clipboard alone.
func (a *trayApp) reviewDiagnostics(
	ctx context.Context,
	preview func(string) (bool, error),
	copyText func(string) error,
) error {
	fetchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	entries, err := a.client.Logs(fetchCtx)
	cancel()
	if ctx.Err() != nil {
		return fmt.Errorf("review diagnostics: %w", ctx.Err())
	}
	var trayEvents []localapi.LogEntry
	if a.diagnostics != nil {
		trayEvents = a.diagnostics.Entries()
	}
	text := formatLogEntries(entries)
	if err != nil {
		a.logger.ErrorContext(ctx, "copy logs")
		if len(trayEvents) == 0 {
			return fmt.Errorf("load diagnostics: %w", err)
		}
		text = "Daemon diagnostics unavailable. Check the local service.\n"
	}
	if text == "" {
		text = "(no log entries)"
	}
	if len(trayEvents) > 0 {
		text = "Tray events\n" + formatLogEntries(trayEvents) + "Daemon events\n" + text
	}
	approved, err := preview(text)
	if err != nil {
		a.logger.ErrorContext(ctx, "preview diagnostics")
		return err
	}
	if ctx.Err() != nil {
		return fmt.Errorf("review diagnostics: %w", ctx.Err())
	}
	if !approved {
		return nil
	}
	if err := copyText(text); err != nil {
		a.logger.ErrorContext(ctx, "clipboard")
		return err
	}
	return nil
}

func (a *trayApp) doRepair(parent context.Context) {
	a.statusMu.Lock()
	if !a.confirmed || a.repairing {
		a.statusMu.Unlock()
		return
	}
	a.confirmed = false
	a.repairing = true
	if a.mRepair != nil {
		a.mRepair.Hide()
	}
	a.statusMu.Unlock()
	defer func() {
		a.statusMu.Lock()
		a.repairing = false
		a.repairGeneration++
		a.statusMu.Unlock()
	}()

	probe, stop := context.WithTimeout(parent, 2*time.Second)
	boot, err := a.client.Boot(probe)
	stop()
	if err != nil || boot.State != localapi.StateRunning || !boot.Linked {
		return
	}

	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()

	if _, err := a.client.Repair(ctx); err != nil && parent.Err() == nil {
		a.logger.ErrorContext(ctx, "repair daemon", slog.Any("error", err))
		systray.SetTooltip("Savecraft — re-pair failed. Preview Diagnostics for details.")
	}

	// State transitions to StateRegistered — pollState will show "Link Account" automatically.
}

func (a *trayApp) showPluginUpdates(ctx context.Context) {
	a.mPluginResult.SetTitle("Checking plugins...")
	a.mPluginResult.Show()
	result := a.doUpdatePlugins(ctx)
	if ctx.Err() == nil {
		a.mPluginResult.SetTitle(result)
		systray.SetTooltip("Savecraft — " + result)
	}
}

func (a *trayApp) doUpdatePlugins(parent context.Context) string {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()

	resp, err := a.client.UpdatePlugins(ctx)
	if err != nil {
		a.logger.ErrorContext(ctx, "update plugins", slog.Any("error", err))
		if resp == nil {
			return "Plugin update failed"
		}
	}

	var parts []string
	if len(resp.Failed) > 0 {
		parts = append(parts, "Failed: "+strings.Join(resp.Failed, ", "))
	} else if err != nil {
		parts = append(parts, "Plugin update failed")
	}
	if len(resp.Updated) > 0 {
		parts = append(parts, "Updated: "+strings.Join(resp.Updated, ", "))
	}
	if len(parts) == 0 {
		return "All plugins up to date"
	}
	return strings.Join(parts, ". ")
}

func (a *trayApp) doRestart() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := a.client.Restart(ctx); err != nil {
		a.logger.ErrorContext(ctx, "restart daemon", slog.Any("error", err))

		// Show a brief tooltip indicating the error.
		systray.SetTooltip("Savecraft — restart failed. Preview Diagnostics for details.")
	}
}
