# Daemon

## Architecture: Interface-Driven with Fakes

The daemon orchestrator (`internal/daemon/`) defines interfaces for all external dependencies: `Watcher`, `Runner`, `WSClient`, `FS`, `PluginManager`. Tests inject hand-written fakes. Real implementations live in separate packages (`internal/runner/`, `internal/watcher/`, etc.) and satisfy the interfaces implicitly.

The `Daemon.Run()` loop: register source (if first boot) → connect WebSocket → send `SourceOnline` → scan configured games → enter event loop (file events, WS commands, context cancellation). On shutdown, send `SourceOffline`.

## First-Boot Source Registration

On first boot, the daemon has no source token. It self-registers by connecting to `/ws/register` (an unauthenticated WebSocket endpoint), sending a `Register` proto message with hostname, OS, and architecture. The server responds with a `RegisterResult` containing a `sct_*` source token, source UUID, a 6-digit link code (20-minute TTL), and the link code expiration time. The daemon then closes the registration WebSocket.

The daemon:
1. Persists the source token and UUID to local config (`~/.config/savecraft/env`)
2. Displays the 6-digit link code to the user (CLI output, tray notification, or terminal banner)
3. Connects to `/ws/daemon` with the source token. The server pushes link state (`SourceLinked` or `RefreshLinkCodeResult`) after `SourceOnline`, so the daemon never polls for link status.
4. If the link code nears expiry, the daemon sends a `RefreshLinkCode` proto message to get a fresh code.

On subsequent boots, the daemon reads the persisted token and skips registration. It restores cached game enrollment only for the same source UUID. A legacy cache without an owner requires a fresh server configuration. It connects to `/ws/daemon` with the source token for all subsequent communication.

## Filesystem Watching

The daemon uses fsnotify to watch save file directories.

**Debounce + hash strategy:**

1. fsnotify fires a write/rename/create event for a watched file extension.
2. Start a 500ms debounce timer. Reset on subsequent events within the window.
3. When the timer expires, queue the path for each game whose filters match it. Each game keeps its own confirmed input, remembered save name and retry state for that path.
4. The daemon compares input content and parser generation with the current confirmed snapshot. Linux can skip reads when device, inode, size, high-resolution change time and modification time are stable across the original read and still match. Directory membership must match too. On uncertain metadata, read and hash the bytes.
5. A complete parse produces a logical save keyed by source session, canonical game and save name. The newest modification time wins among competing slots, with path order breaking ties. A directory uses the newest matching member. Linking or unlinking clears the session cache. Plugin and configuration changes invalidate affected work.
6. The daemon keeps one validated protobuf conversion in memory for reuse when the section names and digests match. Each edited input sends all sections, even if its parsed output is identical, because another device may have changed the stored save. The maximum is 256 sections and 1 MiB combined UTF-8 serialized section data. A valid empty object of sections can clear the final section. Missing sections, invalid data and incomplete directory reads cannot.
7. `ParseCompleted` means parsing succeeded. The daemon updates confirmed state only on a successful storage receipt with the outstanding `push_id`, canonical game, nonempty UUID and matching millisecond timestamp in the current connection. A newer observation retires the previous attempt.

## Recovery and mixed versions

Queued saves, active reads, parses and writes awaiting a receipt appear as pending. A failed write or missing receipt leaves work outstanding. After a 30-second receipt timeout, the daemon retries with exponential backoff. After five retries, the tray shows a failure. A rescan or reconnect starts another retry window for transient failures. A permanent rejection stays parked for that input. The daemon parks a removed save until a server configuration makes it eligible again. A retry of the same uncertain input keeps its original snapshot time and uses a new attempt ID. A real edit advances the snapshot time. The daemon rereads the latest eligible save on retry or restart. It never spools raw save bytes.

When a complete snapshot differs from a cloud copy with an equal or later timestamp, the receiver can return `PUSH_SAVE_ERROR_CONFLICT`. The daemon shows a failed upload, keeps the original timestamp and waits for an edit. Reconnecting does not resubmit that rejected input. A restart can recheck the snapshot. Check your progress on both devices before saving again.

Upgrade the receiver first. Older senders can omit `section_names_complete` and an empty list then preserves stored sections. The new sender sets it even when the list is empty. A receiver that omits `push_id` cannot confirm an upload. On rollback, the tray exposes unresolved work until a compatible receiver returns and the daemon reconciles. See `proto/savecraft/v1/testdata/delivery.json` for hex-encoded uncompressed `Message` frames. The correlated success echoes the clear request's ID and timestamp.

## Save Directory Discovery

1. On startup, after sending `SourceOnline`, daemon calls `PluginManager.Manifests()` to get the full plugin manifest.
2. For each plugin, picks the `default_paths` entry for the current OS (`runtime.GOOS`).
3. Expands path templates: `~` → home directory, `%VAR%` → environment variable.
4. Checks if path exists on disk via `FS.Stat()`. If exists, counts matching files by extension via `FS.ReadDir()`.
5. Sends a single `GamesDiscovered` event listing all found games with paths and file counts.
6. User-set overrides from web UI take precedence over discovered paths when configuring.
7. The UI can re-trigger discovery via the `DiscoverGames` command.

### Save-path allowlist (threat model)

The server is trusted for configuration, but `TestPath` and config-supplied
`SavePath` values are nonetheless constrained client-side to a locally
computed allowlist of plausible save roots (the user's home subtree plus a
small per-OS set of known game/save roots; see `defaultSaveRoots`). This is
**defense-in-depth**: a compromised or malicious server cannot turn
`TestPath` into a home-directory enumeration primitive, nor point `SavePath`
at arbitrary files whose contents would be read and uploaded. Candidate
paths are symlink-resolved (deepest existing ancestor) before a
separator-boundary containment check, so a symlinked save dir cannot escape
the roots. The server may select any path **within** the allowlist; a path
that resolves outside it is refused (`TestPath` returns invalid with no
filenames; the affected game is not configured, scanned, or watched).

## Plugin Loading

1. On startup and every 24 hours, daemon fetches the CI-signed aggregate `/plugins/manifest.json` (+`.sig`) from the **server origin** (origin-pinned) — the same Worker origin that serves the plugin binaries, served verbatim from R2 — and verifies the detached signature against the baked-in key before reading any field. It does not trust the Worker's `/api/v1/plugins/manifest` (that endpoint serves the web UI only). (The daemon **binary** self-update channel is separate and uses the install origin — see "Self-Update" below.)
2. For each plugin: compare local version to manifest version.
3. If update available: download `.wasm` and `.sig` from the (origin-pinned, https) URLs in the verified manifest.
4. Verify Ed25519 signature against baked-in public key. Refuse unsigned/tampered binaries.
5. Replace local `.wasm` file. Re-initialize wazero module for that game.
6. Plugin binaries cached locally per platform:
   - Linux: `$XDG_DATA_HOME/savecraft/plugins/` (default `~/.local/share/savecraft/plugins/`)
   - macOS: `~/Library/Application Support/Savecraft/plugins/`
   - Windows: `%LOCALAPPDATA%\Savecraft\plugins\`
   - Override: `SAVECRAFT_CACHE_DIR` env var

## WebSocket Client (Go)

Uses `github.com/coder/websocket` for context-aware WebSocket with clean shutdown. All messages are binary protobuf (`websocket.MessageBinary`). The daemon constructs typed `proto.Message` structs and calls `proto.Marshal` to send; incoming commands are decoded with `proto.Unmarshal` and dispatched via a type switch on the `Message.Payload` oneof. Both save data (`PushSave`) and status events flow over this single connection.

**Connection lifecycle:**
1. On startup, connect to `wss://api.savecraft.gg/ws/daemon` (or `wss://staging-api.savecraft.gg/ws/daemon` for staging) with bearer token in header. The WebSocket connection is authenticated via source token and routed to a per-source SourceHub DO (keyed by source UUID). The SourceHub forwards events to the user's UserHub DO for UI broadcast.
2. On connect success, send `SourceOnline` message (includes version, platform, os, arch).
3. Listen for incoming binary proto messages (config updates, rescan commands, source updates) in a goroutine. Dispatch via `proto.Unmarshal` + type switch on `Message.Payload`.
4. Send status events as typed proto messages (parse results, errors, game detection).
5. On disconnect, reconnect with exponential backoff: 1s → 2s → 4s → 8s → ... → 60s cap.
6. On graceful shutdown (SIGTERM), send `SourceOffline` message, close connection.

The daemon keeps watching during an outage. Disconnected writes return an error. Reconnection sends `SourceOnline` and rescans for unconfirmed or edited saves. Each outgoing binary message is an independent gzip stream.

## Local API (`internal/localapi`)

The daemon exposes a localhost HTTP API on port 9182 for tray-to-daemon IPC. The server starts early in the boot sequence so endpoints are available before registration completes.

**Endpoints:**
- `GET /boot` — Returns daemon lifecycle state with `deliveryStatus`, `pendingVersion` and sanitized `updateFailure` for the tray. A failed tray check can be retried through Restart even without a pending version.
- `GET /link` — Returns the 6-digit link code and URL during first-boot registration (503 before registration, 404 after linking)
- `GET /logs` — Returns the last 1000 log entries from the in-memory ring buffer
- `GET /status` — Returns uptime, version, connection and watch state, and pending, retrying and failed upload counts. Games are numbered within the current configuration. Source IDs, game IDs, paths and extensions are omitted from the data. Added after subsystem initialization.
- `POST /shutdown` — Triggers graceful daemon shutdown
- `POST /restart` — Triggers service restart via `svcmgr.Control`

The daemon rebuilds each event from known messages and safe fields before writing to the ring buffer or stderr. Warnings and errors include recovery advice. Unknown messages become generic events. The preview applies the same rules to responses from older daemons.

### Getting help

On Windows choose **Preview Diagnostics** in the tray. The preview lists tray events separately from daemon events, each with its own build version. If the daemon is unreachable, you can still review tray failures. Review the sanitized text, then choose **Copy to clipboard** or **Cancel**. Closing the window leaves your clipboard unchanged. On Linux run `~/.local/bin/savecraft-daemon diagnostics` in a terminal to preview locally. Use the installed binary name for other builds.

Share just the relevant lines after reading them. Include the version, component, failure category and what you tried. Timestamps are in UTC. If the daemon cannot start, report the failed step and version. Keep journal output, raw API responses, installer transcripts, env files, pairing links and codes private. Older logs may still contain personal information.

## Service Manager (`internal/svcmgr`)

On Windows x64 run the latest signed `savecraft-setup.exe` under the original Windows login. It handles new installations and upgrades. Use `/quiet` or `/qn` for silent setup. If setup is interrupted, run the same installer again.

Cross-platform service management replacing `kardianos/service`. The daemon binary handles its own service lifecycle via `savecraftd install`, `savecraftd start`, `savecraftd stop`, and `savecraftd uninstall` subcommands.

**Platform backends:**
- **Linux:** systemd user units (`~/.config/systemd/user/`) with security hardening (ProtectSystem, ProtectHome, ReadWritePaths, NoNewPrivileges, RestrictAddressFamilies)
- **macOS:** launchd user agents (`~/Library/LaunchAgents/`) with KeepAlive and RunAtLoad
- **Windows:** Registry `HKCU\Run` key for auto-start. The `stop` command requests shutdown through the local API. Use `start` to run the daemon again.

The `Program` type wraps a `RunFunc` with context cancellation, WaitGroup-based goroutine tracking, and signal handling. `svcmgr.Run()` starts the program, waits for SIGINT/SIGTERM, stops gracefully, and returns any error from the run function.

## Tray Application (`cmd/savecraft-tray`)

A separate binary that displays daemon status in the system tray. Communicates with the daemon exclusively via the local API (no shared memory, no IPC pipes).

**Features:**
- Polls `GET /boot` every 3 seconds to display daemon state
- Preview Diagnostics shows a local snapshot from `GET /logs` and copies only on confirmation
- Restart Daemon: sends `POST /restart` to trigger service restart
- Open Dashboard: opens the Savecraft web frontend in the default browser
- Quit: exits the tray app (does not stop the daemon)

**Platform notes:**
- Linux: uses pure Go dbus backend (no CGO). Preview uses Zenity on non-Windows desktops. Clipboard uses `wl-copy` on Wayland, `xclip` on X11.
- macOS: requires CGO for Cocoa integration.
- Windows: uses WinAPI. `-H=windowsgui` linker flag suppresses console window.
