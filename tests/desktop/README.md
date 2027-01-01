# Desktop acceptance

Run `just test-desktop` from the project environment with Go 1.26. The test
builds a daemon and the repository's echo WASM parser, creates a temporary
profile (including paths with spaces), and serves signed artifacts and
protobuf frames over loopback TLS. A Go build overlay supplies a test public
key and a process-local TLS root. It never replaces a checkout key or changes
the host trust store. Only use synthetic input with echo, which returns its
input in a section.

The Linux VM starts without host disks, shared folders or a network adapter.
It uses a loopback peer and a disposable home inside the initramfs. The
Windows MSI journey requires a fresh GitHub-hosted x64 runner. Both use
the same signed echo, pending-count and correlated receipt checks. The
receipt control also exercises a restart with two push IDs for one save
and a single outstanding attempt.

## Coverage matrix

Each row describes required evidence. A passing row covers only its own scope.

| Environment | Entry point | Assertions |
| --- | --- | --- |
| Linux native process | `just test-desktop` | Signed manual install, registration, a valid initial offer and subsequent linked 404, empty directory watch, first parsed section and correlated acknowledgment, offline edit visible as outstanding before reconnect, nonempty sanitized logs, version upgrade, same-version reinstall, identity and cache reuse. Manual removal uses `uninstall --no-service` with a stubbed manager, sentinel files, mixed cache formats, a redirect, a sparse oversized file and an override. |
| Linux XDG migration | `TestInstalledLifecycle` | Refuse to replace a customized enabled login unit. Preserve its credentials on refusal and manual retry. After retiring the fixture unit, migrate the profile, remove offline and reinstall without recovering the old credentials. |
| Windows x64 native process | `just test-desktop` | Same protocol, parser, local API, reconnect and restart assertions in a temporary profile. The second restart uses the same executable. |
| Disposable Windows x64 MSI delivery | `test-desktop.yml`, `TestMSILifecycle` | WiX installation starts the daemon through Task Scheduler. Check the initial offer, empty directory watch, first confirmed section and a targeted resume notification with a live socket. Refuse reconnects until an offline edit is pending, then confirm it. Check upgrade and repair with reused identity and parser, remove through MSI and verify the save survives. Physical sleep and login require separate tests. |
| Windows x64 automatic upgrade | `test-windows.yml`, setup, interactive and interrupted | Build the pinned WiX predecessor twice with different ProductCodes. On separate clean hosted runners, remove source media and exercise the signed installer offline, including retry after conversion. Check the newer daemon or tray, credentials, unrelated processes and saves, then upgrade again, replay login and uninstall. |
| Disposable Windows x64 desktop | `test-windows.yml`, Windows MSI fixture | WiX install, repair, upgrade, task and tray readiness, account continuity, removal and startup entries at next login. Verify tray behavior and a fresh login in an interactive session. |
| Linux installer | `bash install/test/startup.sh` | Signed fixtures, scripted status, stale code, config migration, private modes and startup failures. |
| Disposable Linux user session | `bash install/test/systemd-vm.sh` on x86_64 NixOS with QEMU | The signed installer starts the real daemon in its user unit. Check watch, upload, offline edit, reconnect, upgrade, reinstall, parser reuse and CLI removal with acknowledged deregistration. The separate probe verifies XDG paths, enforced read-only home, staging and update restart. SteamOS and physical suspend require separate verification. |
| Linux amd64 and arm64 | `just build-daemon linux amd64`, `just build-daemon linux arm64` | Build coverage. Record runtime checks separately by architecture. |
| Distribution | `deploy-install.yml`, `install/test/run-test.sh` in its Docker fixture | Installer Worker responses, signature rejection, no-service behavior and reinstall. |
| Client packages | `just test-go`, `just test-go-race`, `GOEXPERIMENT=jsonv2 go vet ./...`, `just test-rust`, shell checks | Package regressions, coverage gates, concurrency, parser contracts and shell validation. |
| Wire contract | Both generation checks in `deploy-daemon.yml` | Go and RimWorld C# generated outputs match the same proto. |
| Isolated receiver | Separate receiver acceptance | Persisted readback, replay, rejection, deletion and compatibility. The loopback peer checks client behavior only. |

Record the revision, platform, test command, failures and skipped checks with
each run. For performance comparisons use the same host, fixture and build
settings. Record reads, parse count, bytes and allocations per operation,
elapsed time, peak RSS and control latency alongside any resource contention.
