---
name: devlease
description: Lease iOS simulators and Android emulators through the machine-wide `devlease` registry instead of booting or creating them yourself. Use before running an app, tests, screenshots or `flutter run` on a simulator or emulator, when a simulator/emulator is busy, or when you need a device that does not exist yet.
---

# devlease

Claude Code and Codex use the same `devlease` CLI and machine-wide queue. A lease gives one
holder exclusive use. Automatic command checks are separate: Claude Code can register the
`PreToolUse` hook for Bash; that registration does not cover Codex or another runner.

## First: verify the guard

If the project requires a hook, send this command **as a separate shell tool call in the runner
you will use**, before acquiring a lease. Do not combine it with acquisition using `&&` or `;`:

```sh
devlease hook probe
```

`GUARD_VERIFIED` is an **expected pre-execution refusal**, containing the exact text
`probe intercepted by the devlease PreToolUse hook`. The hook exits 2 to refuse the probe;
this is the signal to proceed to acquisition in the next tool call. It does not lease a device.
`GUARD_NOT_VERIFIED` means the probe reached the CLI (exit 1): **stop device work**, report it,
and ask for the hook to be connected to this runner. An unknown command, a different refusal,
success, or any result without the expected interception is also unverified: stop device work.
Continue independent work that needs no device. Do not bypass the guard or change its settings.
`status` checks the registry; calling `hook pretool` yourself only tests the handler, not runner
integration. Claude Code's registration alone does not verify Codex or another runner.

The order is: separate probe call → acquire with `--boot` → device work → release.
A top-level `run --boot` combines the last three steps and releases its lease automatically.

## Rules

1. Take a device with `devlease` before you boot it or run anything on it. Request new devices
   through `request-device`; never create or clone them directly.
2. State how long you need the device with `--ttl`. The machine cap defaults to 30 minutes
   (`devlease config max_ttl` shows seconds). Estimate the work, and take what you need.
3. Give the device back as soon as you finish. If you cannot say when you will finish, use `run`:
   a top-level run releases its lease however the command ends; a nested run preserves its parent.
4. Do not wait around the queue by polling: `acquire` already waits in order and tells you who
   holds the device and for how long. If `--wait` runs out (exit 75), tell the user instead of
   working around the registry.
5. Do not use a device that someone else leased, even if it is booted.

## Commands

```sh
# One command on a device. DEVLEASE_DEVICE (UDID or AVD name) and DEVLEASE_SERIAL (UDID or
# emulator-5554) exist only inside the command, so expand them in `sh -c '...'` with single quotes.
devlease run --kind ios --profile phone --os 27 --ttl 20m --boot --note "login e2e" -- \
  sh -c 'flutter test integration_test -d "$DEVLEASE_SERIAL"'

# Android in Codex or Claude Code: check whether the test package is already installed.
devlease run --kind android --ttl 5m --boot --note "check test package" -- \
  sh -c 'adb -s "$DEVLEASE_SERIAL" shell pm path com.example.app'
```

`free` means available to lease. Apps, accounts and data persist across leases. For a clean
install or upgrade test, inspect the package **on the leased device** before changing it. If
there is an installation you cannot replace, release it and use a suitable QA device.

The guard checks known pool targets against the live process, not just the lease ID or holder
label. For `run` or `acquire --pid`, the owner must be a live ancestor with matching birth time.
For plain `acquire`, the same immediate parent must launch acquisition and the hook. A conflicting
session label also prevents access. If the runner changes processes between calls, prefer one
`devlease run --boot` around the work. The hook inspects command text, not external scripts.

For several shell calls, use the same task-private directory for `lease.json`. Save only stdout:
queue messages and errors go to stderr. Piping through `tail` can hide a failed acquisition.

```sh
devlease acquire --kind android --ttl 15m --boot --note "screenshots" >lease.json || exit $?
serial=$(jq -er '.serial' lease.json) || exit $?
adb -s "$serial" shell wm size           # flutter also takes the serial: flutter ... -d "$serial"

lease=$(jq -er '.lease' lease.json) || exit $?
# If more time is needed: devlease renew "$lease" --ttl 5m
devlease release "$lease"               # shuts the device down
```

On Android, `.id` is the AVD name, `.serial` is the running emulator (e.g. `emulator-5554`),
and `.lease` is the number for `renew` and `release`. Re-read the file in a fresh shell.
`devlease status` shows active lease numbers, holders, time left and the queue. To look up
an active lease by number:
`devlease status --json | jq '.devices[] | select(.lease.id == 117 and .lease.released_at == null)'`.

### Free-device controls and installed apps

Dashboard controls manage free devices only: lease availability is separate from actual
runtime (`running`, `off`, `unknown`). Running does not authorize use. All active leases
(including your own), pending cleanup and concurrent operations block these controls; never
release someone else's lease to enable them. Inside your own lease use its exact serial with
platform tools. A manual dashboard Start leaves the device running and free, with normal idle
shutdown and a restarted idle observation period. It does not grant a lease for subsequent work.

```sh
devlease apps list --kind ios --device EXACT-UDID --json
devlease apps list --kind android --device Pixel_9_API_36 --json
# Destructive: only after the user approves removing this exact app and its data on this device.
devlease apps uninstall --kind android --device Pixel_9_API_36 com.example.app --yes
devlease apps uninstall --kind ios --device EXACT-UDID com.example.app --yes
```

These commands require a running free device and an exact native ID (iOS UDID or Android AVD
name, not a display name/substring/Android serial). `list --json` returns `device` (registry ID),
`kind`, `native_id`, actual `serial`, `generation` (last lease ID or 0), and `apps`: each has `id`, nullable `name`, `type`
(`user`, `system`, `unknown`) and `removable`. Android does not supply display names. An empty array is a
successful empty list, not discovery failure. Plain list prints type, ID and name if available.

Uninstall requires the exact ID and explicit `--yes` confirmation of app/data deletion; it
rechecks the installed type and refuses system, unknown, missing or malformed targets. Android
rechecks the AVD identity at the observed port before app commands. Browser labels and copied
lease environment are not ownership proof. Exit 0 means success; 2 means invalid arguments,
missing confirmation, busy device or unavailable runtime; 1 means backend/protection/registry
failure. After success, list again. Report failures rather than trying raw commands without a lease.

`status --json` adds `devices[].runtime` with `state`, `checked_at`, actual running `port`/`serial`
and `error`. The device's existing `port`/`serial` remain its assigned lease address. The service
observes runtime about every 30 seconds, independently of dashboard GET reads and idle shutdown
configuration. Failed discovery or observations older than 90 seconds become `unknown`, not
`off`; Rescan refreshes explicitly. Without the service, cached runtime can be unknown even
though ordinary registry discovery succeeded. Do not infer the real AVD from an assigned port.

### History

`devlease history --json` returns an array of the latest 100 leases, including active ones;
`--limit 1..1000` selects a different count. Plain `history` prints a summary. It reads stored
facts and checks recorded PIDs with a bounded budget; it never scans devices, reaps or cleans up.
Leases, runs and events use one consistent SQLite read snapshot without blocking writers.
PID liveness is observed afterwards, outside that snapshot, and may reflect a later state.
Use `status` for current registry maintenance. Old rows are migrated additively without invented
context/events; missing durations/context are `null`, missing liveness/outcomes are `unknown`.

`holder` is a declared label, separate from `context`: this invocation's cwd, Git project root,
available Orca worktree ID, PID/birth identity, and the first valid available session ID from
`ORCA_SESSION_ID`, `CODEX_THREAD_ID`, `CLAUDE_SESSION_ID` (named by `session_source`). These labels
are not ownership proof. `owner_pid` is lease-bound; `context.pid` belongs to the CLI invocation.
`liveness`/`owner_liveness` are `alive`, `dead`, `unknown`. Never attribute unknown activity on a
booted device to the last holder. History reports leases, not inspected device activity.

`wait_seconds` measures first acquisition attempt to grant; `lease_seconds` measures grant to
release/current read. `runtime_seconds` is confirmed outer command time, excluding queue, boot
and cleanup. `runs` contains each nested run's context, `borrowed` flag and separate duration;
nested intervals overlap and must not be summed. Unconfirmed/manual/legacy runtimes stay `null`.
Lease `end_reason` stays `released`/`expired`/`holder-dead`. `runs[].reason` separately identifies
`command-exited`, `command-signaled`, `interrupted`, `expired`, `startup-error`,
`owner-disconnected` or `unknown`, with confirmed `exit_code`/`signal`. A child returning 124/143
is not classified as expiry/a signal by its code. `finished_at` is the result recording time;
runtime uses a monotonic measurement. SIGKILL may leave the exact outcome/runtime unknown.

`events` records acquired/renewed, boot-completed/boot-failed, released/expired/holder-dead,
cleanup-completed/cleanup-failed, and run-created/run-finished; `run_id` links to `runs[].id`.
Repeated release does not duplicate lease end; each cleanup retry has its own event. No raw
command, note, arbitrary env, stdout/stderr or backend error text enters new events/run records
or history output. Existing status/database note and cleanup-error fields remain compatible;
do not place secrets in labels, notes or paths. No-lease failed waits are not retained.
History returns 0, or 2 for an invalid limit.

Completed leases, their runs/events and resolved requests are retained for 14 days by default.
Pending cleanup, unfinished runs and active work are protected. Automatic pruning runs at most
daily through the service, status, acquisition or request-device. `devlease db stats` shows counts
and size; `devlease db prune --dry-run` previews eligible counts. `devlease db prune` deletes them
immediately. `devlease config history_retention_days <days>` accepts 1..36500. These commands
return 0 on success, 2 for invalid arguments and 1 for registry failure. Do not change retention
or manually delete history without owner approval. Do not cache an Android serial across leases:
a missing AVD's idle port can be reassigned.
An `approved` request with `registration pending` already created the device. Restore discovery
and run `devlease status --json` or repeat the approval, not device creation. `request-device`
returns 1 while registration is incomplete. Even without `--boot`, Android issuance refuses an
occupied port whose AVD identity cannot be confirmed.

### Nested runs

Inside an existing `run`, a compatible nested `run` reuses its parent's active lease without
another queue, renewal or automatic parent release. The registry must confirm the recorded
owner PID and start time in the nested process's live ancestry. One inherited ID, environment
variables, a holder label, a booted device or an open app is not ownership evidence. A manual
`acquire` cannot lend a lease to nested `run`; use its serial directly for the manual workflow.
All supplied kind/profile/OS/device selectors must match. Put `--boot` on the outer run;
nested runs use the same device without another boot.

The command budget is `min(requested TTL, remaining lease time, enclosing run budget)`.
The device, serial, lease ID and internal deadline are inherited automatically. Do not copy
them to a separate session. `INHERITED_LEASE_REFUSED` (exit 2) means no queue, boot, renewal
or release was attempted. Return to the owning run and check `devlease status --json`; if the
request differs or the run ended, leave that environment and start a separate top-level run.
Do not substitute another holder's ID or silently acquire around a failed inheritance check.

Manual leases without `--pid` survive CLI exit until release or TTL. Process death must be
confirmed; unavailable liveness evidence, including missing birth identity in an old database,
does not justify shutdown. Additive migration preserves old rows. Explicit release and renewal
still work; renewal does not enlarge an already established run command budget.

`run` stops its own command group on TTL, SIGINT, SIGTERM and SIGHUP, and a separate supervisor
also stops it if the CLI owner is killed with SIGKILL. Descendants that intentionally detach
into a separate group/session are unsupported. Signal status is `128 + signal`; command startup
failure is 127. A signal received during release does not replace the completed command's exit code.
After a hard crash, the next registry call reaps a confirmed dead owner or waits
for TTL. The nested run does not automatically release the parent on any of these paths.

The command and its supervisor share a private group. The live owner also kills that group if
the supervisor dies, retaining its unreaped PID until the final signal; it enforces TTL even
if the supervisor is stopped. Before work starts, devlease publishes a group record and a
private inherited lifetime lock in the registry directory. If both controllers die, cleanup
stops that verified group before handing the device to another lease. A surviving group with
missing ownership proof stays reserved with `CLEANUP_PENDING`; confirm that the original command
has stopped, then retry release. Never kill an unknown group or delete `process-*.json` or
`process-*.lock` to force recovery. Commands that deliberately detach or close inherited
ownership descriptors are unsupported.

Android keeps the startup observer until readiness and handoff are confirmed. If the owner
dies before handoff, its unfinished emulator is stopped before reassignment, even when adb
reports the serial absent. A crashed manual `acquire` without a PID still holds the lease
until release or TTL; startup supervision does not convert it into a PID-bound lease.

### Cleanup and unavailable registry

Release and reap reserve the device through confirmed shutdown, outside the common database
transaction and under a device lock inherited by backend children. A crashed cleaner cannot
leave a delayed shutdown able to affect a new lease. Unrelated devices and ordinary hook checks
do not wait for that shutdown. `release --keep-booted` skips device shutdown but stops associated
commands and unfinished startup before reassignment. Deferred cleanup preserves that choice
in `cleanup_shutdown`; it cannot cancel shutdown already in progress. Repeating an old release
never shuts down a newer lease.

`--keep-booted` does not reserve the device. While `devlease serve` runs, it shuts down
booted pool devices after more than 60 minutes without a lease by default, including manual
launches. IDE activity and screen input do not count. Keep a valid lease throughout work.
The service reads `idle_shutdown_minutes` from `~/.devlease/config.yaml` (0 disables idle shutdown).

`CLEANUP_PENDING` means the device stays unavailable. `release` exits 1 and its JSON includes
`cleanup_pending` and `cleanup_error`; `status --json` keeps this record in `.devices[].lease`
even though `released_at` is set. Fix the reported backend failure, confirm any hung call has
finished, then retry `devlease release <old lease>` and `devlease status --json`. Require cleanup
to clear before acquiring. Automatic retries share a backoff starting at 5 seconds and doubling
up to 5 minutes. `status` respects this delay; explicit `release` retries immediately. The service
checks leases in the background independently of dashboard reads.
Never delete the database or lock files, clear a lock by timeout,
or assume a process died. Each call attempts a cleanup record at most once, with a total
30-second cleanup budget, capped by the remaining `--wait` during acquisition. A persistent
failure respects the wait timeout. Confirmed already stopped devices succeed; Android waits
for the serial to disappear after kill.
An occupied device lock does not consume the backend attempt: retrying the lock remains bounded
by `--wait` and does not repeat a failed backend call.

`REGISTRY_UNAVAILABLE` from the CLI exits 1. Stop device work, restore access and verify
`devlease status --json`, then the separate hook probe. Commands without device operations
skip registry and process checks. For commands requiring inspection, the hook refuses on
registry failure (exit 2), with a 0.2-second SQLite wait and no backend shutdown calls.
This does not verify the guard or authorize device work. Process ancestry and locks on macOS
and Linux coordinate trusted local processes, not hostile users with database or
process-control access.

Selectors: `--profile phone|tablet|<part of the name>`, `--os 27.0` (iOS) or `--os 35` (Android API),
`--device "<exact name or id>"`. The shortest working selector is the best one.

Exit codes: `0` ok, `2` bad arguments (for example ttl above the cap), `3` no device in the pool
fits, `4` a creation request waits for a human, `75` no device became free in `--wait`.
Hook refusals also exit `2`; direct CLI execution of `hook probe` exits `1`.
`run` returns the child command's code, or `124` if the lease runs out. The child can itself
return `75` or `124`: do not classify these by code alone. A registry wait timeout reports
`devlease: no <kind> device became free in <wait>` before starting the child. Registry lease
expiry reports `devlease: lease <number> ran out, stopping the command`. Use stderr and execution
context to identify the source; if the child prints similar diagnostics, the code alone still
does not establish the source.

## Decide from the result

| Result | Next step |
| --- | --- |
| `GUARD_VERIFIED` with the exact interception text, refused before execution | Expected; acquire a lease in the next call, then do device work and release. |
| `GUARD_NOT_VERIFIED` / CLI exit 1 | Stop device work, report the missing runner hook, then repeat the separate probe after it is connected. |
| Unknown probe, unknown refusal, success, or missing interception text | Guard unverified; stop device work and report the full diagnostic. |
| `DEVICE_NOT_LEASED` | Acquire before retrying. When unambiguous, the hint uses the real kind and native id (also for Android serials), includes `--boot`, and quotes shell arguments. Otherwise use `devlease status --json` and choose an unambiguous target; control characters or colliding selectors get no generated lease command. |
| `DIRECT_CREATION_FORBIDDEN` | Use `devlease status --json`; if none fits, consult `devlease request-device --help` and request the required kind, name, profile and OS with a reason. |
| `waiting` on stderr | Acquisition is queued; let that call wait. Do not poll, create a device, or use someone else's lease. |
| `INHERITED_LEASE_REFUSED`, exit 2 | Parent unverified or incompatible; return to its run and inspect status. Leave that environment before separate work. |
| `CLEANUP_PENDING`, release exit 1 | Fix the backend, confirm any hung call finished, retry the old release and inspect status JSON; the device stays unavailable. |
| `LEASE_NOT_OWNED` | Stop. Check `devlease status --json`; never release another holder's lease. Use your own `devlease run --boot` for a new operation. |
| `INVALID_HOOK_INPUT` | Stop device work. Report the invalid event to the runner owner and repeat the separate probe after repair. |
| `REGISTRY_UNAVAILABLE` | Stop device work, restore access, then check status and the separate probe. Ordinary commands remain allowed by the hook. |
| `75` with the registry wait-timeout diagnostic | No lease was acquired; report the timeout. A retry or another compatible selector must respect the queue. |
| `124` with the registry lease-expiry diagnostic from `run` | Command stopped; a top-level run releases its lease, a nested run preserves its parent. Check cleanup before continuing. |
| Child exit `75` or `124` without a registry timeout diagnostic | Handle its output; a top-level run releases its lease, a nested run preserves its parent. |
| `3` / no matching pool device | Inspect `status --json`, then use `request-device` if needed. |
| `4` / creation `pending` | Report the request; a human decides. Continue independent work. |
| Other failure or unclear diagnostic source | Report it and inspect the output before retrying device work. |

## A device that is not in the pool

On exit `3`, ask for it. Do not create it yourself.

```sh
devlease request-device --kind android --name Pixel_9_API_36 --profile pixel_9 --os 36 --reason "needs API 36 for the permission test"
devlease request-device --kind ios --name "iPhone 17 Pro 27.0" --profile "iPhone 17 Pro" --os 27.0 --reason "..."
```

Result `exists` means a matching device is already there: use the `id` it returns. `created` means it
is ready, so `acquire` it. `pending` (exit 4) means the pool or the disk is at its limit and a human
decides in the web page; continue with another task or report it. A different `--name` does not
guarantee a fresh device: `exists` may return a matching model and OS under another name.

For a human's `requests approve`, exit 0 means the decision was processed, not that creation
succeeded. Read `status` in JSON. A `failed` result from `request-device` itself exits 1.

If `failed` reports a missing Android image, retry the same request with a **listed local image**
that fits the test, e.g. `--image 'system-images;android-36;google_apis_ps16k;arm64-v8a'`.
If none fits, report the missing image. Leave SDK installation to the user.

## For the user

The web page (`devlease serve`, default `http://127.0.0.1:7788`) shows the registry, holders, queue,
actual runtime, memory and caches. It starts/shuts down free devices, searches installed apps
and confirms user-app removal on running free devices, approves requests and cleans caches.
System and unclassified apps are protected. Limits: `devlease config`.
