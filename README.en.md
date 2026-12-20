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
lease holder. If the registry itself is broken, the hook lets the command through.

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
For one command, `run --boot` performs these three steps and releases the lease when it ends:

```sh
devlease run --kind ios --profile phone --ttl 20m --boot -- sh -c 'flutter test -d "$DEVLEASE_SERIAL"'
```

For multiple calls, use `acquire --boot`, save the lease JSON, work with its `serial`, then call
`devlease release <lease>` (the number from JSON). The [skill](skills/devlease/SKILL.md) shows how
to read it. Release shuts the device down by default; `release --keep-booted` preserves its
running state when the user needs it.

| Result | Next step |
| --- | --- |
| `GUARD_VERIFIED`, exact interception text, refused before execution | Expected; acquire a lease in the next call, then work and release. |
| `GUARD_NOT_VERIFIED`, CLI exit 1 | Stop device work and report the missing runner hook; after it is connected, repeat the separate probe. |
| Unknown probe, unknown refusal, success, or missing interception text | Guard unverified; stop device work and report the full diagnostic. |
| `DEVICE_NOT_LEASED` | Acquire first. An unambiguous hint uses the actual kind and native id, includes `--boot`, and quotes shell arguments; Android serials map to the AVD id. For ambiguity, colliding selectors or control characters, use `devlease status --json` and choose an unambiguous target. |
| `DIRECT_CREATION_FORBIDDEN` | Check `devlease status --json`; if none fits, consult `devlease request-device --help` and supply kind, name, profile, OS and reason. |
| `waiting` on stderr | Acquisition is queued; let that call finish without polling or bypassing the queue. Do not use another holder's lease. |
| `75` with the registry wait-timeout diagnostic | No lease acquired; report the timeout. Retrying or selecting another compatible device must respect the queue. |
| `124` with the registry lease-expiry diagnostic from `run` | Command stopped, lease released; report expiry, then acquire again to continue. |
| Child exit `75` or `124` without a registry timeout diagnostic | Handle the child failure using its output; `run` releases the lease. |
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
