# Troubleshooting

[devlease](../README.en.md) · [Русский](troubleshooting.md)

Check the diagnostic on stderr, not just the exit code. Use `devlease status --json` for current state and [history](history.en.md) for previous runs.

## The hook refused a command

[Verify the hook in the runner you use](agents.en.md#verify-the-hook).

| Result | Next step |
| --- | --- |
| `GUARD_VERIFIED`, exact interception text, refused before execution | Expected; acquire a lease in the next call, then work and release. |
| `GUARD_NOT_VERIFIED`, CLI exit 1 | Stop device work and report the missing runner hook; after it is connected, repeat the separate probe. |
| Unknown probe, unknown refusal, success, or missing interception text | Guard unverified; stop device work and report the full diagnostic. |
| `DEVICE_NOT_LEASED` | Acquire first. An unambiguous hint uses the actual kind and native id, includes `--boot`, and quotes shell arguments; Android serials map to the AVD id. For ambiguity, colliding selectors or control characters, use `devlease status --json` and choose an unambiguous target. |
| `LEASE_NOT_OWNED` | Do not use another holder's device. Check `devlease status --json`. If the caller changes, release only your own lease and use `devlease run --boot`. |
| `INVALID_HOOK_INPUT` | Check that the runner sends a valid Bash JSON event, then retry the separate probe. |
| `DIRECT_CREATION_FORBIDDEN` | Check `devlease status --json`; if none fits, consult `devlease request-device --help` and supply kind, name, profile, OS and reason. |

## Queue and lease issues

| Result | Next step |
| --- | --- |
| `waiting` on stderr | Acquisition is queued; let that call finish without polling or bypassing the queue. Do not use another holder's lease. |
| `INHERITED_LEASE_REFUSED`, exit 2 | Parent unverified or incompatible; return to its run and check the registry. Leave the old environment for separate work. |
| `CLEANUP_PENDING`, release exit 1 | Device unavailable; fix the backend, confirm any hung call finished, retry the old release and check status JSON. |
| `REGISTRY_UNAVAILABLE` | The hook allows ordinary commands, but device work stops; restore registry access, then repeat status and the separate probe. |

## Exit codes

| Result | Next step |
| --- | --- |

For the exact timeout messages and other codes, see the [CLI reference](cli.en.md#exit-codes).

## Incomplete release

A shutdown failure or timeout leaves `cleanup_pending=true`, a reason in `cleanup_error`, and
`CLEANUP_PENDING`; `release` exits 1. In `status --json`, this record remains in `.devices[].lease`
even with `released_at` set and does not indicate an active lease. Fix the reported backend
failure and confirm any hung call has finished, then retry `devlease release <old lease>` and
`devlease status --json`: cleanup must clear before acquisition. Do not delete the database
or lock files or clear a lock based on a timer or assumed process death.

For example, if the affected lease was `42`, after resolving the underlying failure run:

```sh
devlease release 42
devlease status --json
```

If the device stays reserved, see [how cleanup works](architecture.en.md). Do not delete `process-*.json` or `process-*.lock`.
