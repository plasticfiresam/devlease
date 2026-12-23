# AI agents and command checks

[devlease](../README.en.md) · [Русский](agents.md)

Add the [devlease skill](../skills/devlease/SKILL.md) directory to your agent’s skills directory. The skill tells the agent how to lease devices. It does not intercept commands.

Codex leases devices with the same CLI; Claude Code's hook registration does not apply to Codex.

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

It blocks `simctl create|clone`, `avdmanager create avd` and `flutter emulators --create`, and any
command that drives a pool device (`boot`, `install`, `launch`, `flutter run -d`, `adb -s`,
`emulator -avd` and the like) while nobody holds a lease on it. The hook checks neighbouring shell
commands separately: `cd … && devlease run …` passes and a subsequent command outside `devlease`
is checked on its own. A literal MR description in quotes or `--description "$(cat <<'EOF' …)"`
is treated as text.

The hook inspects command text, not external scripts or the identity of the
lease holder. Commands without device operations, such as `git status`, skip both registry
and process checks. For probes and commands that require inspection, if the registry is
broken or busy, the hook lets the command through with
`REGISTRY_UNAVAILABLE`; this does not verify the guard or authorize device work. The hook's
SQLite wait is capped at 0.2 seconds; it does not run shutdown or wait for a device cleaner.

[Troubleshoot refusals and unavailable registries](troubleshooting.en.md)
