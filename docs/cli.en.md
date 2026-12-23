# Commands and exit codes

[devlease](../README.en.md) · [Русский](cli.md)

`devlease --help` lists the commands. For command-specific options, try `devlease run --help`.
If your project requires a hook, [verify interception](agents.en.md#verify-the-hook) in a
separate tool call before acquiring a lease.

## Device status

```sh
devlease status
devlease status --json
```

`status` (alias `list`) shows devices and the queue. In JSON, each entry in `devices` has a
`native_id`, `serial` and `lease`. For an active lease, `lease.id` is its number and
`lease.released_at` is `null`. A released lease with `cleanup_pending` still set means the
device remains unavailable until [cleanup finishes](troubleshooting.en.md#incomplete-release).

`devlease history --json --limit 10` returns the ten most recent leases, including active ones.
[History](history.en.md) does not refresh device state.

## Installed apps

These commands manage a **running, free** device. They refuse all active leases (including
your own), unfinished cleanup and concurrent device operations. Do not release someone else's
lease to enable them. For work inside your own lease, use its exact serial with platform tools.

```sh
devlease apps list --kind ios --device EXACT-UDID --json
devlease apps list --kind android --device Pixel_9_API_36 --json
devlease apps uninstall --kind android --device Pixel_9_API_36 com.example.app --yes
devlease apps uninstall --kind ios --device EXACT-UDID com.example.app --yes
```

`--device` accepts only the exact `native_id`: an iOS UDID or Android AVD name, not a display
name, substring or Android serial. `list --json` returns an object with `device` (registry ID),
`native_id`, `kind`, actual running `serial`, `generation` (last lease ID or 0) and `apps`.
If a lease intervenes after listing, the dashboard requires a fresh list and confirmation.
Each app has `id`, nullable `name`,
`type` (`user`, `system`, `unknown`) and a `removable` flag. Plain `list` prints type, ID and available display name.
iOS supplies names where available; Android's package manager supplies package IDs only.

`uninstall` requires an exact bundle/package ID and `--yes`, explicitly confirming deletion
of the app **and its data** on that device. It re-reads installed types immediately before
removal and refuses system, unknown, missing and malformed targets. Android verifies the real
AVD name at the observed console port before app commands; assigned ports are not identity.
Successful uninstall prints JSON; list again to refresh. Exit 0 means success, 2 means invalid
arguments, missing confirmation, offline/unknown runtime or a busy device, and 1 means a backend,
protection or registry error.

The dashboard can start/shut down free devices and inspect apps without acquiring or ending a
lease. A successful manual start leaves the device free and running; ordinary idle shutdown
still applies and its observation interval restarts. `status --json` includes a cached
`runtime` object per device: `state` (`running`, `off`, `unknown`), `checked_at`, actual running
`port`/`serial`, and `error`. The top-level device `port`/`serial` remain the assigned lease
address for compatibility. Runtime discovery runs in the service about every 30 seconds,
even when idle shutdown is disabled. Rescan refreshes it explicitly. Dashboard state reads
do not inspect devices; an observation older than 90 seconds, or failed discovery, becomes
`unknown`. Without the service, cached runtime can be unknown even after `status` discovers
the installed inventory.

## One command: run

For example, check an Android device’s screen resolution without Flutter:

```sh
devlease run --kind android --ttl 5m --boot -- \
  sh -c 'adb -s "$DEVLEASE_SERIAL" shell wm size'
```

Put the program and its arguments after `--`. `run` passes three identifiers to the program:

| Variable | `acquire` JSON field | Value |
| --- | --- | --- |
| `DEVLEASE_DEVICE` | `id` | Simulator UDID or Android AVD name |
| `DEVLEASE_SERIAL` | `serial` | UDID or emulator serial, such as `emulator-5554` |
| `DEVLEASE_LEASE` | `lease` | Lease number for `renew` and `release` |

A top-level `run` releases its lease when the command ends. A compatible [nested run](architecture.en.md)
uses the parent’s lease without releasing it. Put `--boot` on the outer `run`.

## Options for run and acquire

| Option | Usage |
| --- | --- |
| `--kind` | Required: `ios` or `android`. |
| `--ttl` | Required: duration from grant, including boot, e.g. `30s` or `15m`. Default cap: 30 minutes. |
| `--wait` | Time to wait for a lease. Defaults to `20m`; `0` means do not wait. |
| `--boot` | Start the device and wait until ready. Without it, devlease does not boot the device. |
| `--profile` | `phone`, `tablet` or a case-insensitive part of the name. |
| `--os` | iOS version (`27` includes `27.0`) or Android API level (`35`). |
| `--device` | Exact name or `native_id`. For Android use the AVD name, not `emulator-5554`. |
| `--note` | Short description of the task, visible to others in the queue. |

All filters must match. Specify durations in seconds or with an `s`, `m` or `h` suffix.
When a device is busy, the command prints `waiting` once to stderr and waits for a result.
Do not start a second request to bypass the queue.

## Multiple commands: acquire and release

`acquire` prints JSON to stdout without setting variables in the calling shell.
This example uses `jq` and `adb` in a task-specific working directory:

```sh
devlease acquire --kind android --ttl 15m --boot >lease.json || exit $?
lease=$(jq -er '.lease' lease.json) || exit $?
serial=$(jq -er '.serial' lease.json) || exit $?
adb -s "$serial" shell wm size
devlease release "$lease"
```

In a fresh shell, read `lease.json` again. If the script exits early, find your lease with
`status` and release it. Without `--pid`, the lease outlives the `acquire` command.
Use `acquire --pid <PID>` to tie the lease to a specific process.

- `devlease renew 42 --ttl 10m` sets the deadline **ten minutes from now**, not ten minutes
  after the previous deadline. Renewal does not extend an existing `run` command’s time budget.
- `devlease release 42` shuts the device down, preserving apps and data.
- `devlease release 42 --keep-booted` leaves the device running but ends the lease.
  This flag cannot cancel a shutdown in progress or prevent [idle shutdown](configuration.en.md#idle-shutdown).

Replace `42` with your own lease number.

## New device

If **no device matches** (exit 3), request one. If a matching device is busy, wait in the
queue instead of creating a copy.

```sh
devlease request-device --kind android --name Pixel_9_API_36 \
  --profile pixel_9 --os 36 --reason "Test permissions on API 36"
```

For `request-device`, `--profile` is an Xcode simulator type or Android SDK device definition,
not the `phone` or `tablet` filter.

| `status` | Next step |
| --- | --- |
| `exists` | A device has the same name or matching model and OS. Check its details and use the returned `id`. |
| `created` | The new device is ready. Lease it with `run` or `acquire`. |
| `pending` | Report the `request` number to a human for approval. |
| `approved` | If `result` says `registration pending`, the device already exists. Fix the issue and repeat `devlease requests approve <id>` or wait for discovery. This does not create another device. |
| `failed` | Check the cause. For a missing Android image, retry with a listed local image using `--image`. |

At the [pool or disk limit](configuration.en.md), a human decides in the dashboard or via
`devlease requests list` followed by `devlease requests approve <id>` or
`devlease requests reject <id>`. If no suitable Android image is installed, devlease shows
a `sdkmanager` command for a human to run. It does not download images.

Exit code `0` from `requests approve` means the decision was processed. Check `status` in the
JSON response: creation can still return `failed`. For `request-device`, `failed` exits `1`.

## Other commands

- [`config`, `serve`, `service install` and `service uninstall`](configuration.en.md) — settings and dashboard.
- [`hook pretool` and `hook probe`](agents.en.md) — handle agent commands and verify hook integration.

## Exit codes

| Code | Meaning for devlease |
| ---: | --- |
| 0 | Success |
| 1 | Device startup, registry or cleanup error, or a hook probe that was not intercepted |
| 2 | Invalid arguments, refused lease inheritance or hook refusal |
| 3 | No matching device |
| 4 | Creation request needs approval |
| 75 | Queue wait timed out |
| 124 | `run` stopped the command at its deadline |
| 127 | Child command failed to start |
| `128 + signal` | Signal termination |

`run` also passes through the child’s exit code. In particular, `75` and `124` alone do not
prove a timeout. Check stderr and timing: the child can print similar messages too.
A signal received during device release does not change the completed command's exit code.

- `devlease: no <kind> device became free in <wait>` — the command never started.
- `devlease: lease <number> ran out, stopping the command` — the lease expired during execution.

[Diagnostics and recovery](troubleshooting.en.md)
