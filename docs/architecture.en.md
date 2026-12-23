# How devlease works

[devlease](../README.en.md) · [Русский](architecture.md)

Clients sharing a [registry directory](configuration.en.md) use the same SQLite file in WAL mode.
Writes start with `BEGIN IMMEDIATE` so two requests cannot claim the same free device.
The CLI does not need the web service to be running.

## How the queue works

Normal registry operations refresh each platform’s device list at most once a minute. If no device
matches, the request exits with code 3. If a match exists but is busy or the platform is at its
lease limit, the request waits up to `--wait`.

Order depends on compatibility. If the first agent needs an iPhone, a second agent can take a free
iPad immediately. When an iPhone becomes available, the first agent has priority. Each Android
emulator gets its own port. The same AVD never starts twice.
When an AVD disappears, its history remains. Its port can be reused only after checking for
leases, pending cleanup, owned processes and an occupied port pair. If adb is unavailable,
the port stays reserved. Both ports are checked again at assignment. Before reusing a running
emulator or stopping it, devlease checks the AVD name. A returning AVD may receive a different
serial, but the previous lease retains its original serial.

## When a lease ends

The clock starts at grant time, before boot. An explicit `release` ends the lease early. Registry
operations also check deadlines and bound processes. Unless process death is confirmed, the lease
remains until release or expiry. A manual lease without `--pid` outlives the `acquire` command.
Reading [history](history.en.md), listing requests and refreshing the dashboard do not trigger cleanup.
`devlease serve` checks leases in the background, waiting three seconds between passes. Without
the service, `status` and device acquisition still check expiry and owner liveness.

## Nested run and ownership

A nested `devlease run` reuses a compatible active parent `run` lease without queuing again,
renewing it, or releasing the parent on exit. Compatibility includes `kind`, `profile`, `os`
and `device`. The recorded PID, process start time and a chain of live ancestors establish
the parent. Environment variables, a lease number, a running app, a booted device or the
same holder label alone do not establish ownership. Put `--boot` on the outer `run`: a nested
run uses its device without booting it again.

The nested command's budget is the minimum of its requested `--ttl`, the lease's remaining
time and the enclosing run's budget. `DEVLEASE_DEVICE`, `DEVLEASE_SERIAL`, `DEVLEASE_LEASE`
and the internal deadline are passed automatically; do not copy them into an independent
session. A manual `acquire` is not a parent `run`. An unverified, stale or incompatible inherited
ID returns `INHERITED_LEASE_REFUSED` and exit 2 without queuing, booting, renewing or releasing.
Return to the owning run and check `devlease status --json`; for different work, start a separate
top-level run after leaving the old environment. Do not substitute someone else's ID.

## Stopping processes

On TTL, SIGINT, SIGTERM or SIGHUP, `run` stops only its command's process group, with a bounded
grace period and SIGKILL for survivors. A separate supervisor also stops this group when the
CLI itself receives SIGKILL. After a crash, the next registry call reaps the lease on confirmed
owner death, or it expires by TTL. Commands that deliberately detach into another session or
process group are unsupported. Signal exit codes are `128 + signal`; command startup failure
is 127. Explicit `renew` and `release` remain available; renewal changes the registry TTL but
does not enlarge an already established run command budget. A nested run never calls them
automatically for its parent.

The supervisor and command share a group created by devlease. If the supervisor receives
SIGKILL, the CLI kills the group before release, retaining the unreaped supervisor PID through
the final signal. The CLI also checks the deadline independently: a stopped supervisor cannot
pause TTL. A private inherited lifetime lock and group record are published in the registry
directory before the command's launch gate opens. If both controllers die, cleanup stops the
verified group before shutdown or reassignment. If the group survives without ownership proof,
the device stays reserved with a diagnostic; an unknown group is never killed by assumption.
Commands that deliberately detach or close inherited ownership descriptors are unsupported.
Do not delete the registry's internal `process-*.json` or `process-*.lock` files.

Android startup has the same supervision until readiness and handoff of the running emulator
are confirmed. Owner death stops an unfinished startup; an absent adb serial alone does not
prove startup processes have stopped. A manual `acquire` without a PID still keeps its lease
after a crash until explicit release or TTL.

## Cleanup before reassignment

Release and expiry keep the device unavailable until shutdown completes. Cleanup runs under
a device-specific lock outside the common SQLite transaction. The backend child inherits the
lock, so it remains protected if its cleaner crashes. Other devices and ordinary hook checks
do not wait for this shutdown. Repeating an old release cannot shut down a newer lease.
`--keep-booted` skips device shutdown but stops associated commands and unfinished startup
before reassignment. The deferred cleanup retains this choice in `cleanup_shutdown`; the flag
cannot cancel a shutdown that already started.

One call attempts each
cleanup at most once, with a total budget of 30 seconds or, for `acquire`, the remaining `--wait`.
An occupied device lock does not consume that backend attempt; waiting stays within `--wait`.
A persistent failure does not trigger an endless retry loop. Retry rechecks the current cleanup,
device identity and absence of a newer active lease. A confirmed already stopped device succeeds;
Android also waits for its serial to disappear after kill.

After a cleanup failure, automatic retries across all clients wait five seconds initially.
The delay doubles on repeated failures up to five minutes. The device remains unavailable until
cleanup succeeds. After fixing the cause, `devlease release <id>` retries immediately.

If the emulator console refuses the connection (`Connection refused`), devlease checks
`adb get-state` once. Only `device … not found` for that serial confirms shutdown;
`offline` does not.

If shutdown fails, follow the [recovery steps](troubleshooting.en.md#incomplete-release).

## Compatibility and limits

Upgrades preserve existing records and IDs. Pruned lease and request IDs are never reassigned.
An old row without a process
start time cannot establish inherited ownership; unknown liveness does not trigger shutdown.
The CLI returns 1 for `REGISTRY_UNAVAILABLE`: stop device work, restore database access, then
check `status --json` and the separate hook probe. Ancestry and locking require macOS or Linux
(`flock`, `waitid`); this coordinates trusted local processes and does not isolate a user who can edit
the database or kill arbitrary processes.
