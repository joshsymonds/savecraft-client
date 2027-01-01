# Monitoring and file work

The native watcher admits names and coalesces one timer per plain file or
directory save. It holds up to 256 pending paths and 100 emitted notices.
Neither queue carries payload bytes. When full, it signals a sweep through
a separate one-slot error channel. Producers drop the notice and return.
A sweep checks the entire enabled, plugin-ready inventory, including games
that failed every registration. One background loop runs sweeps
every ten seconds. It compares member
names, sizes, modification times and, on Linux and Windows, file identity
and change time. A second overflow during a sweep schedules another pass.
The same worker coalesces rescan requests per enrolled game. A manual
rescan starts its retry window when the worker reaches it, leaving
outstanding receipts eligible while it waits. Unenrollment revokes logical
ownership immediately. The worker removes unused native watches after
the walk. The event loop can accept receipts, send heartbeats and stop
throughout. A blocked filesystem call may outlive shutdown until it returns.

One worker runs reads, archive assembly and parsing. A pending job contains
names and configuration only. The pending map is keyed by path, sized for
the current eligible inventory plus 256 new notices. A rescan replaces
obsolete names. Retiring a game removes its queued jobs immediately.
Retry ticks coalesce with an active read while a live edit can queue
a follow-up. There is no additional payload queue, including blocked
producers. Retries use the same worker, after 50 and 100 milliseconds.
Further transient errors use the existing delivery backoff. A vanished
world retires its retry. A vanished member causes a fresh enumeration
without a permissions alarm. A size failure parks the save with a visible
limit and preserves the last confirmed state. Duplicate observations of
the same oversized input do not send another failure. A smaller edit can
proceed through normal verification and delivery. After a missed removal,
a complete inventory retires absent confirmations and parked failures.
Active reads, outstanding receipts and scheduled retries retain their
delivery state. A partial listing cannot establish absence.

Each upload attempt gets a new `push_id`. Replaying the same unconfirmed
input from the owning path keeps its original `parsed_at`, including after
`RETRYABLE`. An earlier attempt may have committed before another device
saved. A local edit advances the revision even if the parser produces the
same sections.

`SAVE_REMOVED` parks the logical save across edits, manual rescans and
same-account reconnects. A server `ConfigUpdate` can signal a restore even
when the game settings are unchanged. The daemon rechecks eligible removed
saves using the current inventory and skips exclusions. Another removal
response parks the save again.

Directory payloads use the parser's existing 64 MiB per member and 128 MiB
aggregate limits. The worker preflights sizes, allocates one archive, then
reads directly into each member slot and checks for growth with one byte.
Before parsing, the worker repeats the filtered walk and compares the
member names and file stamps with those observed before the read. Missing
metadata or a changed world triggers a retry. A canceled walk stops at the
current filesystem call, which can finish after shutdown.
Archive storage equals the accepted bytes rounded up separately to 512-byte
blocks, plus tar headers including extended records and two final blocks.
Headers, padding and the two final blocks together must fit in 4 MiB,
independently of the payload size. This allows at most 8,190 members
with 512-byte headers, fewer with padding or extended headers. The
serializer writes into a fixed buffer of at most 132 MiB. A plain save
uses one exact allocation of at most 512 MiB.
Both kinds of input check the open handle against allowed roots and read
in transfers of at most 1 MiB. Windows cancellation targets the pending
overlapped transfer, preserving the shared handle and oplock until the
operation drains. These bounds cover active payload bytes. Inventory
names and metadata scale with the directory listing. WASM memory,
structured output, the allocator and OS caches are separate costs.

On Linux, run each measurement in a fresh process for a separate peak RSS
from /proc/self/status. The tests also log Go allocation deltas. The archive
fixtures include a synthetic parser and compressed messages. Their fixed
overhead allowance is 4 MiB for success or 2 MiB for early aggregate rejection.

```sh
export GOEXPERIMENT=jsonv2
go test -run '^$' -bench '^BenchmarkPlainBoundary$' -benchtime=1x -v ./internal/daemon
for case_name in mixed-false mixed-true; do
    go test -count=1 -v -run "TestStalledBurst/$case_name" ./internal/watcher
done
for case_name in oversize near aggregate; do
    go test -count=1 -v -run "TestArchiveBudget/$case_name" ./internal/daemon
done
```

Watching reports successful registrations and their eligible files.
An existing empty root has zero files and an active registration. A missing
root produces GameNotFound. Partial or failed coverage sends ConfigResult
with a per-game error. Recovery sends a successful result. A watch status
or metadata observation says nothing about cloud delivery.
