# devlease

A machine-wide lease registry for iOS simulators and Android emulators.

[Русская версия](README.md)

Ten coding agents on one machine each boot a simulator, and when none is free they create another
one: the disk fills with devices and the memory with emulators nobody uses. `devlease` keeps a
fixed pool, hands each device to one agent at a time for a period the agent states, makes the
others wait in order, and gives a human one page to see and clean it all.

```sh
devlease status
devlease serve        # http://127.0.0.1:7788
```

For device work: separate hook probe → acquire with `--boot` → work → release
(see [Workflow and responses](#workflow-and-responses)).

## Install

```sh
uv tool install git+https://github.com/plasticfiresam/devlease
# or: pipx install git+https://github.com/plasticfiresam/devlease
```

Python 3.11 or newer, no other dependencies. macOS with Xcode (`xcrun simctl`) and the Android SDK
(`ANDROID_HOME`, default `~/Library/Android/sdk`) for the real devices.

## How it behaves

- **A fixed pool.** The devices the system already has are the pool (`devlease status` rescans at
  most once a minute). Agents do not create devices; they ask (see below).
- **A lease has a period.** `--ttl` is required and capped machine-wide (default 30 minutes; a longer
  value is refused). `renew` extends it, each time by at most the cap. A lease also ends when the
  process given with `--pid` dies, and `run` stops its command when the lease runs out.
  A manual lease without `--pid` lasts until explicit `release` or TTL, independently of CLI exit.
  Unknown process liveness is not treated as death: wait for TTL or release explicitly.
- **A fair queue.** `acquire` waits when nothing matching is free, says once who holds what and for
  how long, and serves waiters in order: a later agent may take a device only if no earlier waiter
  could use it. `--wait` bounds the wait (exit 75 when it runs out, like `heavy`).
- **Limits on what runs at once.** `limit_ios` and `limit_android` (default 2 each) cap the leased
  devices, so memory stays bounded however large the pool is.
- **Android emulators get their own ports.** The lease reports the serial (`emulator-5554`), and
  one AVD is never started twice.
- **Release shuts the device down** (`simctl shutdown`, `adb emu kill`), also for expired leases.
  Apps and their data persist. For a clean-install test, check the leased device for the package first.
- **`devlease status`** shows the active lease number for `renew` and `release`, its holder and the
  minutes and seconds left. Scripts can use `status --json`.
- **Writes are serialised** by `BEGIN IMMEDIATE` in a SQLite file (WAL) under `~/.cache/devlease`
  (`DEVLEASE_DIR` moves it), so every checkout and agent shares one registry.

Exit codes: `0` ok, `2` bad arguments (or a hook refusal), `3` nothing in the pool matches,
`4` a creation request waits for a human, `75` the wait ran out, `124` (`run`) the lease ran out.
`run` also returns the child's code, including `75` and `124`: the code alone is insufficient.
A registry wait timeout reports `devlease: no <kind> device became free in <wait>` before the
child starts. Registry lease expiry reports `devlease: lease <number> ran out, stopping the command`.
Check stderr and execution context: a child can also print similar messages.

## History and launch context

`devlease history` shows the latest 100 leases, including active ones; `history --json` returns
an array, and `--limit 1..1000` changes the selection size. It reads stored facts and performs
bounded checks of recorded PIDs, without device scanning, reap or cleanup. An elapsed lease
may therefore have no recorded end reason until a normal registry operation observes it.
Leases, runs and events share one consistent SQLite snapshot without blocking writers;
PID checks happen after that snapshot closes and reflect a later OS observation.

`holder` is a declared label (`DEVLEASE_HOLDER` or cwd). Separate `context` records this
invocation's `cwd`, Git project root, available `ORCA_WORKTREE_ID`, PID and process birth identity.
The first valid available `ORCA_SESSION_ID`, `CODEX_THREAD_ID` or `CLAUDE_SESSION_ID` supplies
`session_id`; `session_source` identifies its source. This is context, not ownership proof.
`owner_pid` is the lease-bound PID, distinct from an exited `acquire` process.
`liveness`/`owner_liveness` are `alive`, `dead` or `unknown`. Missing facts are never guessed.
History does not identify current activity on a booted device or assign unknown activity to its
last holder. Old rows retain unknown context and have no invented events.

- `wait_seconds`: first acquisition attempt to grant, separate from command execution.
- `lease_seconds`: grant to release, or to the current read for an active lease.
- `runtime_seconds`: confirmed outer `run` command duration, excluding queue, boot and cleanup.
  `runs` records each nested invocation's own interval and context (`borrowed=true`). Nested
  intervals overlap the outer run and are not added together. Unconfirmed duration before a
  result arrives, after a hard crash, or for manual/legacy leases stays `null`.

`end_reason` preserves lease reasons: `released`, `expired`, `holder-dead`. Separately,
`runs[].reason` records `command-exited`, `command-signaled`, `interrupted`, `expired`,
`startup-error`, `owner-disconnected` or `unknown`, with confirmed `exit_code` and `signal`.
A child returning `124`/`143` is thus distinct from TTL/signal termination. `finished_at`
is the result recording time; `runtime_seconds` uses a separate monotonic measurement.
After SIGKILL the result may remain unknown even after reap confirms owner death.

`events` records acquisition, renewal, boot, lease end, cleanup and run creation/completion;
`run_id` links an event to `runs[].id`. Repeating release does not duplicate lease end;
a cleanup retry has its own event. Errors are event types without error text. New events/run
records and `history` output never copy commands, `--note`, arbitrary environment variables,
stdout/stderr or backend errors. Existing `note`/`cleanup_error` fields in status and the database
remain compatible: keep secrets out of labels, notes and paths. Failed waits that never acquire
a lease are not retained, and records have no automatic retention limit.

## A device that is not in the pool

```sh
devlease request-device --kind android --name Pixel_9_API_36 --profile pixel_9 --os 36 --reason "..."
```

If a matching device exists, its id is returned. Otherwise the device is created at once while the
pool is below `max_devices_<kind>` (default 8 iOS, 4 Android) and the disk has `min_free_gb` free
(default 20); past that the request waits for a human in the web page or
`devlease requests approve|reject <id>`. If the Android image is missing, the error lists installed
images for that API to retry with `--image`. If there are none, it shows the `sdkmanager` command
for a human to run. The registry never downloads images.

## Enforcement

Rules in a prompt are easy to skip, so add a hook. For Claude Code, in `~/.claude/settings.json`:

```json
{ "hooks": { "PreToolUse": [ { "matcher": "Bash",
  "hooks": [ { "type": "command", "command": "devlease hook pretool" } ] } ] } }
```

It blocks `simctl create|clone`, `avdmanager create avd` and `flutter emulators --create`, and any
command that drives a pool device (`boot`, `install`, `launch`, `flutter run -d`, `adb -s`,
`emulator -avd` and the like) while nobody holds a lease on it. The hook checks neighbouring shell
commands separately: `cd … && devlease run …` passes and a subsequent command outside `devlease`
is checked on its own. A literal MR description in quotes or `--description "$(cat <<'EOF' …)"`
is treated as text. The hook inspects command text, not external scripts or the identity of the
lease holder. If the registry is broken or busy, the hook lets the command through with
`REGISTRY_UNAVAILABLE`; this does not verify the guard or authorize device work. The hook's
SQLite wait is capped at 0.2 seconds; it does not run shutdown or wait for a device cleaner.

Codex leases devices with the same CLI; Claude Code's hook registration does not apply to Codex.

## Workflow and responses

If a project requires the hook, first send the probe **as a separate shell tool call in the
actual runner** you will use. Do not combine it with acquisition using `&&` or `;`:

```sh
devlease hook probe
```

The expected result is a **pre-execution refusal**, `GUARD_VERIFIED` with the exact substring
`probe intercepted by the devlease PreToolUse hook`. The hook exits 2 to refuse the probe;
this confirms interception, so acquire a lease in the next call. If the probe reaches the CLI,
it exits 1 with `GUARD_NOT_VERIFIED`: stop device work, report it and ask for the hook to be
connected to this runner. An unknown command, another refusal, success, or a missing expected
interception also leaves the guard unverified. Continue independent work without devices;
do not bypass the guard or change its settings yourself. A successful `status` only confirms
registry access; calling `hook pretool` yourself only tests the handler.

After verification, acquire a lease in the next call, do device work, then release the device.
For one command, a top-level `run --boot` performs these steps and releases its lease when it ends:

```sh
devlease run --kind ios --profile phone --ttl 20m --boot -- sh -c 'flutter test -d "$DEVLEASE_SERIAL"'
```

For multiple calls, use `acquire --boot`, save the lease JSON, work with its `serial`, then call
`devlease release <lease>` (the number from JSON). The [skill](skills/devlease/SKILL.md) shows how
to read it. Release shuts the device down by default; `release --keep-booted` preserves its
running state when the user needs it.

### Nested run and ownership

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

### Incomplete release

Release and expiry keep the device unavailable until shutdown completes. Cleanup runs under
a device-specific lock outside the common SQLite transaction. The backend child inherits the
lock, so it remains protected if its cleaner crashes. Other devices and ordinary hook checks
do not wait for this shutdown. Repeating an old release cannot shut down a newer lease.
`--keep-booted` skips device shutdown but stops associated commands and unfinished startup
before reassignment. The deferred cleanup retains this choice in `cleanup_shutdown`; the flag
cannot cancel a shutdown that already started.

A shutdown failure or timeout leaves `cleanup_pending=true`, a reason in `cleanup_error`, and
`CLEANUP_PENDING`; `release` exits 1. In `status --json`, this record remains in `.devices[].lease`
even with `released_at` set and does not indicate an active lease. Fix the reported backend
failure and confirm any hung call has finished, then retry `devlease release <old lease>` and
`devlease status --json`: cleanup must clear before acquisition. Do not delete the database
or lock files or clear a lock based on a timer or assumed process death. One call attempts each
cleanup at most once, with a total budget of 30 seconds or, for `acquire`, the remaining `--wait`.
An occupied device lock does not consume that backend attempt; waiting stays within `--wait`.
A persistent failure does not trigger an endless retry loop. Retry rechecks the current cleanup,
device identity and absence of a newer active lease. A confirmed already stopped device succeeds;
Android also waits for its serial to disappear after kill. If the emulator console refuses the
connection, devlease checks `adb get-state` once. Only `device … not found` for that serial
confirms shutdown; `offline` does not.

Older databases gain fields without replacing their records. An old row without a process
start time cannot establish inherited ownership; unknown liveness does not trigger shutdown.
The CLI returns 1 for `REGISTRY_UNAVAILABLE`: stop device work, restore database access, then
check `status --json` and the separate hook probe. Ancestry and locking require POSIX (`ps`,
`flock`, `waitid`); this coordinates trusted local processes and does not isolate a user who can edit
the database or kill arbitrary processes.

| Result | Next step |
| --- | --- |
| `GUARD_VERIFIED`, exact interception text, refused before execution | Expected; acquire a lease in the next call, then work and release. |
| `GUARD_NOT_VERIFIED`, CLI exit 1 | Stop device work and report the missing runner hook; after it is connected, repeat the separate probe. |
| Unknown probe, unknown refusal, success, or missing interception text | Guard unverified; stop device work and report the full diagnostic. |
| `DEVICE_NOT_LEASED` | Acquire first. An unambiguous hint uses the actual kind and native id, includes `--boot`, and quotes shell arguments; Android serials map to the AVD id. For ambiguity, colliding selectors or control characters, use `devlease status --json` and choose an unambiguous target. |
| `DIRECT_CREATION_FORBIDDEN` | Check `devlease status --json`; if none fits, consult `devlease request-device --help` and supply kind, name, profile, OS and reason. |
| `waiting` on stderr | Acquisition is queued; let that call finish without polling or bypassing the queue. Do not use another holder's lease. |
| `INHERITED_LEASE_REFUSED`, exit 2 | Parent unverified or incompatible; return to its run and check the registry. Leave the old environment for separate work. |
| `CLEANUP_PENDING`, release exit 1 | Device unavailable; fix the backend, confirm any hung call finished, retry the old release and check status JSON. |
| `REGISTRY_UNAVAILABLE` | The hook allows ordinary commands, but device work stops; restore registry access, then repeat status and the separate probe. |
| `75` with the registry wait-timeout diagnostic | No lease acquired; report the timeout. Retrying or selecting another compatible device must respect the queue. |
| `124` with the registry lease-expiry diagnostic from `run` | Command stopped; a top-level run releases its lease, a nested run preserves its parent. Check cleanup before continuing. |
| Child exit `75` or `124` without a registry timeout diagnostic | Handle its output; a top-level run releases its lease, a nested run preserves its parent. |
| `3`, no matching pool device | Inspect `status --json`, then use `request-device` if needed. |
| `4`, request `pending` | Report the request number; a human decides. Continue independent work. |
| Other failure or unclear diagnostic source | Report it and inspect the output before retrying device work. |

## The web page

`devlease serve [--port 7788]` serves one page on `127.0.0.1`: every device with its state, holder,
time left and resident memory; the queue; creation requests with Approve and Reject; host memory
and disk; and the caches (Xcode DerivedData and DeviceSupport, Gradle, Android build cache, uv, npm,
unavailable simulators) with their sizes and a Clean button. A cache that its tool is using (for
example Gradle while Android Studio runs) asks for confirmation first.

The page only offers the fixed list of caches; it takes no path or command from the browser, and
POSTs need a custom header and a local `Host`.

To keep it running as a macOS LaunchAgent: `devlease service install` (and `uninstall`).

## Settings

`devlease config` shows the numbers; `devlease config max_ttl 1800` changes one. Keys: `max_ttl`
(seconds), `limit_ios`, `limit_android`, `max_devices_ios`, `max_devices_android`, `min_free_gb`,
`port`.

## For agents

The skill in [`skills/devlease`](skills/devlease/SKILL.md) tells an agent how to use all this. Link
that folder into the agent's skills directory.

## Develop

```sh
PYTHONPATH=src python3 -m unittest discover -s tests -v
```

The tests run the real CLI, hook and web service against a fake device list.
