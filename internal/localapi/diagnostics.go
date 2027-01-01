package localapi

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
)

// Match released builds and the staging format in compute-version. Never
// pass through arbitrary version strings from a plugin or an older daemon.
var buildVersion = regexp.MustCompile(`^(dev|v?[0-9]+\.[0-9]+\.[0-9]+|0\.0\.0-dev\.[0-9]+\.[0-9a-f]{7})$`)

// DiagnosticVersion returns only recognized build versions for display.
func DiagnosticVersion(version string) string {
	if buildVersion.MatchString(version) {
		return version
	}
	return unknownValue
}

// Shared event names keep daemon logging and the diagnostic allowlist in sync.
const (
	daemonStartingEvent   = "daemon starting"
	daemonShutdownEvent   = "daemon shutting down"
	ComponentUpdateFailed = "component update failed"
	SaveRejected          = "save rejected"
)

// Only recognized, literal event names may reach a diagnostic sink. Unknown
// messages include stdlib log.Printf output, which may be entirely user data.
// Derive advice locally even for legacy /logs responses.
func diagnosticEvent(message string) (event, component, recovery string) {
	switch message {
	case "starting daemon", daemonStartingEvent, daemonShutdownEvent, "loaded config from cache",
		"failed to save config cache", "failed to get hostname", "config update received", "close runner",
		"restart failed", daemonStartupFailed:
		return message, "daemon", "Check configuration and restart the daemon."
	case "credential storage failed":
		return message, "configuration", "Check config folder permissions and disk space."
	case "configuration failed", "invalid regex file pattern", "config save path outside allowed roots, refusing game",
		"test path outside allowed save roots, refusing to enumerate":
		return message, "configuration", "Check daemon settings and allowed save folders."
	case "source registered",
		"source linked to user",
		"link code received",
		registrationFailed,
		"repair daemon",
		"repair failed":
		return message, "pairing", "Check connectivity and reopen Link Account."
	case "websocket dial failed, retrying", "websocket connected", "websocket connected, announcing online",
		"websocket not connected, retrying after backoff", "ws send dropped, not connected", "failed to send message",
		"force reconnect requested", "force reconnect signal received, skipping backoff", "close for force reconnect failed",
		"websocket closing", "close response body failed", "power resume detected, forcing websocket reconnect",
		"failed to unmarshal command", "failed to marshal proto message":
		return message, "connection", "Check network access and wait for reconnection."
	case "plugin parse failed", "parsing save file", parseCompleted, "suppressed repeated plugin parse failure",
		"section data is not a JSON object, skipping", "failed to unmarshal section data", "failed to convert section data to proto struct",
		"failed to marshal section for hashing":
		return message, "parser", "Let the game finish saving and check for plugin updates."
	case SaveRejected,
		"push acknowledged",
		"pushing save data",
		"save write failed",
		"save data unchanged, skipping push",
		"failed to marshal PushSave message":
		return message, "upload", "Check the connection and confirm the latest save on the dashboard."
	case "game directory not found", "game discovered", watchingGame, "scanning game directory", "initializing game",
		"save directory unavailable", "remove stale watch", "watch events lost, reconciliation scheduled", "failed to read save",
		"game disabled", "game removed by server", "game path changed", "save removed by server", "new game configured",
		"save directories found", "save files found", "save file vanished before read", "failed to read save file",
		"directory-unit member unreadable, skipping", "directory-unit member exceeds size cap, skipping",
		"failed to build directory-unit archive", "watcher remove failed", "fsnotify error", "close watcher":
		return message, "watcher", "Check the configured save folder and read permissions."
	case ComponentUpdateFailed,
		"daemon update available",
		"daemon update failed",
		"tray update failed",
		"daemon update already in progress; ignoring duplicate request",
		"update verification failed",
		"skipping plugin: requires newer daemon",
		"refusing plugin: manifest version older than cached (anti-rollback)",
		"skipping plugin update: manifest version older than cached (anti-rollback)",
		"plugin missing from manifest; cached verification failed",
		"cached plugin failed verification; re-downloading":
		return message, "updater", "Check for a current signed release and retry the update."
	case "plugin missing from manifest; loading cached":
		return message, "plugins", "Check for plugin updates before relying on the cached parser."
	case "plugin updated", "plugin update available", "plugin download failed", "failed to download plugin",
		pluginUpdateFailed, "plugin update check failed",
		"update plugins", "update plugins failed", "failed to fetch plugin manifests", "failed to update cached version",
		"failed to cache plugin", "failed to load update", "failed to download update", "failed to download update sig",
		"failed to cache update", "failed to reload local plugin", "failed to read local plugin dir", "failed to start plugin watcher",
		"failed to read cached plugin missing from manifest", "plugin reload channel full, skipping", "close plugin watcher":
		return message, "plugins", "Check network and disk access, then retry plugin updates."
	case "local API server failed",
		"local API server shutdown failed",
		"write JSON response",
		"copy logs",
		"restart daemon":
		return message, "local API", "Check that the daemon is running and the local port is available."
	case "open link", "open dashboard", "launch tray", "pairing dialog", "open browser from dialog",
		"toast notification", "toast fallback", "supervisor: start daemon failed", "supervisor: spawning daemon",
		"supervisor: daemon restart initiated", "supervisor: requesting daemon start via service manager":
		return message, "tray", "Restart the tray and check the daemon status."
	case "clipboard", "preview diagnostics":
		return message, "tray", "Check desktop clipboard and dialog support, then retry."
	default:
		return "unrecognized event", "client", "Check daemon status and retry the operation."
	}
}

// UpdateDiagnostic derives both local and remote advice from a known step.
// Older or unrecognized errors get neutral advice, never a guessed cause.
func UpdateDiagnostic(step string) (category, advice string) {
	switch step {
	case "signature verification":
		return step, "Update signature verification failed. Use a current signed release."
	case "origin":
		return step, "Update origin rejected. Check the official installation source."
	case "version check":
		return step, "Update version check failed. Use a newer release."
	case "sha256 mismatch":
		return step, "Update checksum mismatch. Download a fresh signed release."
	case "storage":
		return step, "Update storage failed. Check disk space and permissions."
	case "download":
		return step, "Update download failed. Check connectivity and retry."
	default:
		return unknownValue, "Update failed. Check the release and retry."
	}
}

// Never forward a numeric enum value or untrusted text from an older daemon.
func rejectionDiagnostic(reason string) (category, advice string) {
	switch reason {
	case "PUSH_SAVE_ERROR_TOO_LARGE":
		return reason, "Check the save size and plugin output."
	case "PUSH_SAVE_ERROR_TOO_MANY_SECTIONS":
		return reason, "Check the number of sections produced by the plugin."
	case "PUSH_SAVE_ERROR_INVALID_INPUT":
		return reason, "Check for plugin updates and retry the save."
	case "PUSH_SAVE_ERROR_CONFLICT":
		return reason, "Cloud copy kept. Check your progress before saving again."
	case "PUSH_SAVE_ERROR_SAVE_REMOVED":
		return reason, "Restore the removed save on the dashboard to resume uploads."
	default:
		return unknownValue, "Check the save on the dashboard and check for plugin updates."
	}
}

func parseCategory(value string) string {
	switch value {
	case "corrupt_file", "resource_limit", "unsupported_version":
		return value
	default:
		return "parse_error"
	}
}

// diagnosticHandler rebuilds records before either buffering or formatting.
// In particular, never call Resolve, Error or String on supplied values, and
// never let an inner handler preformat With attributes or group names.
type diagnosticHandler struct {
	inner   slog.Handler
	version string
	capture func(LogEntry)
}

// NewDiagnosticHandler applies the same policy to loggers without a ring.
func NewDiagnosticHandler(inner slog.Handler, version string) slog.Handler {
	switch inner.(type) {
	case *RingBuffer, *diagnosticHandler:
		return inner
	default:
		return &diagnosticHandler{inner: inner, version: DiagnosticVersion(version)}
	}
}

func (h *diagnosticHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}
func (h *diagnosticHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *diagnosticHandler) WithGroup(string) slog.Handler      { return h }

func (h *diagnosticHandler) Handle(ctx context.Context, raw slog.Record) error {
	version := h.version
	var category string
	raw.Attrs(func(attr slog.Attr) bool {
		if attr.Value.Kind() == slog.KindString {
			switch attr.Key {
			case "error_type":
				category = attr.Value.String()
			case "version":
				if version == "" && raw.Message == daemonStartingEvent {
					version = DiagnosticVersion(attr.Value.String())
				}
			}
		}
		return true
	})
	entry := safeEntry(raw.Time, raw.Level, raw.Message, version, category)
	if h.capture != nil {
		h.capture(entry)
	}
	record := slog.NewRecord(raw.Time.UTC(), raw.Level, entry.Message, 0)
	for key, value := range entry.Attrs {
		record.AddAttrs(slog.Any(key, value))
	}
	if err := h.inner.Handle(ctx, record); err != nil {
		return fmt.Errorf("write diagnostic: %w", err)
	}
	return nil
}

func safeEntry(at time.Time, level slog.Level, msg, version, category string) LogEntry {
	event, component, recovery := diagnosticEvent(msg)
	attrs := map[string]any{"component": component}
	if version != "" {
		attrs["version"] = version
	}
	switch event {
	case SaveRejected:
		attrs["error_type"], recovery = rejectionDiagnostic(category)
	case "plugin parse failed":
		attrs["error_type"] = parseCategory(category)
	case "daemon update failed", "tray update failed":
		attrs["error_type"], recovery = UpdateDiagnostic(category)
	}
	if level >= slog.LevelWarn {
		attrs["recovery"] = recovery
	}
	return LogEntry{Time: at.UTC().Format(time.RFC3339), Level: level.String(), Message: event, Attrs: attrs}
}

// FormatDiagnostics is also the trust boundary for older daemons. Do not
// interpolate arbitrary keys, levels, timestamps, advice or nested values.
func FormatDiagnostics(entries []LogEntry) string {
	var out strings.Builder
	for _, entry := range entries {
		level := slog.LevelWarn
		switch entry.Level {
		case "DEBUG":
			level = slog.LevelDebug
		case "INFO":
			level = slog.LevelInfo
		case "ERROR":
			level = slog.LevelError
		}
		at, err := time.Parse(time.RFC3339, entry.Time)
		when := "unknown time"
		if err == nil {
			when = at.UTC().Format(time.RFC3339)
		}
		version, hasVersion := entry.Attrs["version"].(string)
		if !hasVersion {
			version = unknownValue
		}
		category, hasCategory := entry.Attrs["error_type"].(string)
		if !hasCategory {
			category = ""
		}
		safe := safeEntry(at, level, entry.Message, DiagnosticVersion(version), category)
		fmt.Fprintf(&out, "[%s] %s %s", when, safe.Level, safe.Message)
		for _, key := range []string{"component", "version", "error_type", "recovery"} {
			if value, ok := safe.Attrs[key]; ok {
				fmt.Fprintf(&out, " %s=%s", key, value)
			}
		}
		out.WriteByte('\n')
	}
	return out.String()
}

const (
	registrationFailed = "registration failed"
	watchingGame       = "watching game"
)

const (
	unknownValue   = "unknown"
	parseCompleted = "parse completed"
)
