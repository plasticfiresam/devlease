# Lease history

[devlease](../README.en.md) · [Русский](history.md)

```sh
devlease history --limit 10
devlease history --json --limit 1
```

`devlease history` shows the latest 100 leases, including active ones; `history --json` returns
an array, and `--limit 1..1000` changes the selection size. It reads stored facts and performs
bounded checks of recorded PIDs, without device scanning, reap or cleanup. An elapsed lease
may therefore have no recorded end reason until a normal registry operation observes it.
Leases, runs and events share one consistent SQLite snapshot without blocking writers;
PID checks happen after that snapshot closes and reflect a later OS observation.

For current availability, use `devlease status`. History does not record waits that ended without a lease.

## Who started the command

`holder` is a declared label (`DEVLEASE_HOLDER` or cwd). Separate `context` records this
invocation's `cwd`, Git project root, available `ORCA_WORKTREE_ID`, PID and process birth identity.
The first valid available `ORCA_SESSION_ID`, `CODEX_THREAD_ID` or `CLAUDE_SESSION_ID` supplies
`session_id`; `session_source` identifies its source. This is context, not ownership proof.
`owner_pid` is the lease-bound PID, distinct from an exited `acquire` process.
`liveness`/`owner_liveness` are `alive`, `dead` or `unknown`. Missing facts are never guessed.
History does not identify current activity on a booted device or assign unknown activity to its
last holder. Old rows retain unknown context and have no invented events.

## Queue time vs. command time

- `wait_seconds`: first acquisition attempt to grant, separate from command execution.
- `lease_seconds`: grant to release, or to the current read for an active lease.
- `runtime_seconds`: confirmed outer `run` command duration, excluding queue, boot and cleanup.
  `runs` records each nested invocation's own interval and context (`borrowed=true`). Nested
  intervals overlap the outer run and are not added together. Unconfirmed duration before a
  result arrives, after a hard crash, or for manual/legacy leases stays `null`.

## Why the lease and command ended

`end_reason` preserves lease reasons: `released`, `expired`, `holder-dead`. Separately,
`runs[].reason` records `command-exited`, `command-signaled`, `interrupted`, `expired`,
`startup-error`, `owner-disconnected` or `unknown`, with confirmed `exit_code` and `signal`.
A child returning `124`/`143` is thus distinct from TTL/signal termination. `finished_at`
is the result recording time; `runtime_seconds` uses a separate monotonic measurement.
After SIGKILL the result may remain unknown even after reap confirms owner death.

## Events and data retention

`events` records acquisition, renewal, boot, lease end, cleanup and run creation/completion;
`run_id` links an event to `runs[].id`. Repeating release does not duplicate lease end;
a cleanup retry has its own event. Errors are event types without error text. New events/run
records and `history` output never copy commands, `--note`, arbitrary environment variables,
stdout/stderr or backend errors. Existing `note`/`cleanup_error` fields in status and the database
remain compatible: keep secrets out of labels, notes and paths.

History is retained for 14 days by default. Completed leases are removed with their runs and
events, as are `created`, `failed` and `rejected` requests. Active leases, unfinished runs,
pending cleanup and unresolved requests are protected. Age starts at the latest of lease release,
run completion and last event, or at the decision time for requests.

`serve` checks in the background. Without the service, `status`, device acquisition or
`request-device` triggers the same check. Automatic pruning runs at most once per day per registry.
Before the first such operation on an existing registry, preview the eligible row counts:

```sh
devlease db stats
devlease db prune --dry-run
devlease db prune
```

The last command immediately deletes eligible records. Set the period with
`devlease config history_retention_days 14`. SQLite may reuse freed space without shrinking the file.
