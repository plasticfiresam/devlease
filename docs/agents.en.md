# AI agents and command checks

[devlease](../README.en.md) · [Русский](agents.md)

Add the [devlease skill](../skills/devlease/SKILL.md) directory to your agent’s skills directory. The skill tells the agent how to lease devices. It does not intercept commands.

Codex leases devices with the same CLI. Claude Code's hook registration does not intercept
ordinary terminal input or register a hook in other agents.

## Set up Claude Code

Make sure Claude Code can find `devlease` on `PATH`. Merge this entry into `~/.claude/settings.json`, keeping any other settings and hooks:

```json
{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "Bash",
        "hooks": [
          {
            "type": "command",
            "command": "devlease hook pretool"
          }
        ]
      }
    ]
  }
}
```

## Verify the hook

If a project requires the hook, first send the probe **as a separate shell tool call in the
actual runner** you will use. Do not combine it with acquisition using `&&` or `;`:

```sh
devlease hook probe
```

The expected result is a **pre-execution refusal**, `GUARD_VERIFIED` with the exact substring
`probe intercepted by the devlease PreToolUse hook`. The hook exits 2 to refuse the probe;
this confirms interception, so acquire a lease in the next call.

If the probe reaches the CLI,
it exits 1 with `GUARD_NOT_VERIFIED`: stop device work, report it and ask for the hook to be
connected to this runner. An unknown command, another refusal, success, or a missing expected
interception also leaves the guard unverified. Continue independent work without devices;
do not bypass the guard or change its settings yourself. A successful `status` only confirms
registry access; calling `hook pretool` yourself only tests the handler.

## Use a device

After verification, acquire a lease in the next call, do device work, then release the device.
For one command, a top-level `run --boot` performs these steps and releases its lease when it ends:

```sh
devlease run --kind ios --profile phone --ttl 20m --boot -- sh -c 'flutter test integration_test -d "$DEVLEASE_SERIAL"'
```

For multiple calls, use `acquire --boot`, save the lease JSON, work with its `serial`, then call
`devlease release <lease>` (the number from JSON). The [skill](../skills/devlease/SKILL.md) shows how
to read it. Release shuts the device down by default; `release --keep-booted` preserves its
running state when the user needs it.

Use the [Flutter and React Native examples](../examples/README.md) with Make or mise. They already call `devlease run`: do not wrap them again. Keep the probe outside the task.

## What the hook checks

The hook blocks direct creation and cloning (`simctl create`, `simctl clone`,
`avdmanager create avd`, `flutter emulators --create`). Recognized operations on known pool
devices, including `simctl shutdown`, `flutter run -d`, `adb -s` and `emulator -avd`,
require **your own** active lease. Sharing a name with another device does not grant access to it.

- For `run` and `acquire --pid`, the owner must be a live ancestor of the hook with matching PID
  and start time. A plain `acquire` requires the same immediate parent process. Its exit does
  not cancel the manual lease: you must still release it.
- A lease number, directory, holder or session label alone does not grant access.
  If the runner uses different processes for each call, put the entire operation inside
  `devlease run --boot`. Never release someone else's lease after `LEASE_NOT_OWNED`.
- If a required registry check fails, the hook refuses with exit 2 (`REGISTRY_UNAVAILABLE`).
  SQLite waits are capped at 0.2 seconds. It never invokes an SDK or waits for device cleanup.

Ordinary commands (`git status`, `go test`, `npm run build`) skip registry and process checks.
The hook checks neighbouring commands separately: `cd … && devlease run …` passes but a
following command outside `devlease` is checked independently. Literal quoted MR descriptions
are not commands. The hook sees only the supplied text, cannot inspect external scripts or
resolve every dynamic target, and is not system-wide isolation.

[Troubleshoot refusals and unavailable registries](troubleshooting.en.md)
