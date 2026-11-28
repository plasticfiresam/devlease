---
name: devlease
description: Lease iOS simulators and Android emulators through the machine-wide `devlease` registry instead of booting or creating them yourself. Use before running an app, tests, screenshots or `flutter run` on a simulator or emulator, when a simulator/emulator is busy, or when you need a device that does not exist yet.
---

# devlease

Claude Code and Codex use the same `devlease` CLI and machine-wide queue. A lease gives one
holder exclusive use. Automatic command checks are separate: Claude Code can register the
`PreToolUse` hook for Bash; that registration does not cover Codex or another runner.

If the project requires a hook, send **`devlease hook probe` as a separate shell tool call in the
runner you will use**. Look for a tool refusal containing `probe intercepted by the devlease
PreToolUse hook`. If the probe reaches the CLI (exit 1), is unknown, or gets any other result,
report the unverified guard and continue with work that needs no device. `status` checks the
registry; calling `hook pretool` yourself only tests the handler.

## Rules

1. Take a device with `devlease` before you boot it or run anything on it. Request new devices
   through `request-device`; never create or clone them directly.
2. State how long you need the device with `--ttl`. The machine cap defaults to 30 minutes
   (`devlease config max_ttl` shows seconds). Estimate the work, and take what you need.
3. Give the device back as soon as you finish. If you cannot say when you will finish, use `run`:
   it releases the device however the command ends.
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
an active lease by number: `devlease status --json | jq '.devices[] | select(.lease.id == 117)'`.

Selectors: `--profile phone|tablet|<part of the name>`, `--os 27.0` (iOS) or `--os 35` (Android API),
`--device "<exact name or id>"`. The shortest working selector is the best one.

Exit codes: `0` ok, `2` bad arguments (for example ttl above the cap), `3` no device in the pool
fits, `4` a creation request waits for a human, `75` no device became free in `--wait`.
`run` returns the child command's code, or `124` if the lease runs out.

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

If `failed` reports a missing Android image, retry the same request with a **listed local image**
that fits the test, e.g. `--image 'system-images;android-36;google_apis_ps16k;arm64-v8a'`.
If none fits, report the missing image. Leave SDK installation to the user.

## For the user

The web page (`devlease serve`, default `http://127.0.0.1:7788`) shows the registry, holders, queue,
memory and caches, and cleans caches. Limits: `devlease config`.
