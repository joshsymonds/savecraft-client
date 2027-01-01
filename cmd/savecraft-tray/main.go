// Package main is the entry point for the Savecraft tray application.
// It displays daemon status in the system tray and provides menu items
// for previewing diagnostics, restarting the daemon, and opening the dashboard.
package main

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"

	"fyne.io/systray"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/localapi"
	"github.com/joshsymonds/savecraft-client/internal/selfupdate/handoff"
)

const (
	linkCodeFlag = "--link-code"
	linkURLFlag  = "--link-url"
)

// iconBytes is set per-platform: .ico on Windows, .png elsewhere.
// See icon_windows.go and icon_other.go.

// Overridden via ldflags at build time for staging/production.
var (
	releaseVersion     = "dev"
	appName            = "savecraft"
	defaultStatusPort  = "9182"
	defaultFrontendURL = "https://my.savecraft.gg"
)

func main() {
	replacement, err := handoff.Await()
	if err != nil {
		os.Exit(1)
	}
	// The MSI guard and scheduled bootstrap must also work before a
	// profile exists. Resolve the endpoint only for interactive startup.
	if runInstaller() {
		return
	}
	client, port, err := trayClient()
	if err != nil {
		_ = showToast(
			"Savecraft startup failed",
			"Check the Savecraft profile and status port, then restart the tray.",
			"",
		)
		os.Exit(1)
	}

	frontendURL := os.Getenv("SAVECRAFT_FRONTEND_URL")
	if frontendURL == "" {
		frontendURL = defaultFrontendURL
	}

	release, singleErr := acquireSingleton()
	if singleErr != nil {
		return
	}
	defer release()

	app := newTrayApp(client, os.Stderr)
	logger := app.logger
	slog.SetDefault(logger)

	logger.Info("starting tray", slog.String("version", releaseVersion))
	sup := newSupervisor(buildStartDaemonFunc(logger))
	sup.toastFunc = func(title, body, clickURL string) {
		_ = showToast(title, body, clickURL)
	}
	sup.logger = logger

	app.frontendURL = frontendURL
	app.sup = sup

	systray.Run(func() {
		app.onReady(func() bool {
			return publishTrayReady(replacement, handoff.Ready, func() {
				app.reportBoot = trayReporter(port, replacement)
			})
		})
	}, app.onExit)
}

func newTrayApp(client *localapi.Client, stderr io.Writer) *trayApp {
	ring := localapi.NewDaemonRingBuffer(localapi.DefaultBufferSize, slog.NewTextHandler(stderr, nil), releaseVersion)
	return &trayApp{client: client, logger: slog.New(ring), diagnostics: ring}
}

func trayClient() (*localapi.Client, string, error) {
	port, err := envfile.StatusPort(appName, defaultStatusPort)
	if err != nil {
		return nil, "", fmt.Errorf("read tray status port: %w", err)
	}
	client, err := localapi.NewProfileClient("http://localhost:"+port, appName)
	if err != nil {
		return nil, "", fmt.Errorf("open tray client: %w", err)
	}
	return client, port, nil
}

// parseLinkArgs extracts --link-code and --link-url from the given args slice.
func parseLinkArgs(args []string) (code, url string) {
	for i, arg := range args {
		switch {
		case arg == linkCodeFlag && i+1 < len(args):
			code = args[i+1]
		case strings.HasPrefix(arg, linkCodeFlag+"="):
			code = strings.TrimPrefix(arg, linkCodeFlag+"=")
		case arg == linkURLFlag && i+1 < len(args):
			url = args[i+1]
		case strings.HasPrefix(arg, linkURLFlag+"="):
			url = strings.TrimPrefix(arg, linkURLFlag+"=")
		}
	}

	return code, url
}

// openBrowser opens a URL in the user's default browser.
func openBrowser(url string) error {
	var args []string

	switch runtime.GOOS {
	case "darwin":
		args = []string{"open", url}
	case "windows":
		args = []string{"rundll32", "url.dll,FileProtocolHandler", url}
	default:
		args = []string{"xdg-open", url}
	}

	return runCommand(args[0], args[1:]...)
}

// copyToClipboard copies text to the system clipboard.
func copyToClipboard(text string) error {
	var args []string

	switch runtime.GOOS {
	case "darwin":
		args = []string{"pbcopy"}
	case "windows":
		args = []string{"clip"}
	default:
		if os.Getenv("WAYLAND_DISPLAY") != "" {
			args = []string{"wl-copy"}
		} else {
			args = []string{"xclip", "-selection", "clipboard"}
		}
	}

	return runCommandWithStdin(args[0], text, args[1:]...)
}

// formatLogEntries formats log entries as human-readable text for clipboard.
func formatLogEntries(entries []localapi.LogEntry) string {
	return localapi.FormatDiagnostics(entries)
}

func publishTrayReady(replacement bool, accept func() error, signal func()) bool {
	if replacement && accept() != nil {
		return false
	}
	signal()
	return true
}
