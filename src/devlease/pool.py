"""The registry rules: who may hold which device, for how long, in what order."""
import contextlib
import fcntl
import json
import math
import os
import re
import shutil
import subprocess
import sys
import time
from collections import defaultdict
from dataclasses import dataclass
from pathlib import Path

from . import backends, retention
from .db import cfg, snapshot, state_dir, tx

KINDS = ("ios", "android")
CLEANUP_DELAYS = (5, 10, 20, 40, 80, 160, 300)


def launch_context():
    """Snapshot only this invocation; labels and environment are not ownership proof."""
    cwd = Path.cwd()
    project = next((p for p in (cwd, *cwd.parents) if (p / ".git").exists()), None)
    info = process_info(os.getpid())
    context = {"cwd": str(cwd), "project": str(project) if project else None,
               "worktree": None, "session_id": None, "session_source": None,
               "pid": os.getpid(), "pid_start": info[1] if info else None}
    for key in ("ORCA_SESSION_ID", "CODEX_THREAD_ID", "CLAUDE_SESSION_ID"):
        value = os.environ.get(key, "")
        if re.fullmatch(r"[A-Za-z0-9_.:-]{1,160}", value):
            context.update(session_id=value, session_source=key)
            break
    value = os.environ.get("ORCA_WORKTREE_ID", "")
    if value and len(value) <= 1024 and all(c.isprintable() for c in value):
        context["worktree"] = value
    return context


def event(con, lease_id, name, *, at=None, shutdown=None, run_id=None, source=None):
    """Structured lifecycle facts only; never accept command text, notes or output."""
    con.execute("INSERT INTO lease_events(lease_id, at, event, shutdown, run_id, source) VALUES(?,?,?,?,?,?)",
                (lease_id, time.time() if at is None else at, name, shutdown, run_id, source))


def run_created(con, lease_id, borrowed):
    context = json.dumps(launch_context())
    with tx(con):
        run_id = con.execute(
            "INSERT INTO lease_runs(lease_id, borrowed, context, created_at) VALUES(?,?,?,?)",
            (lease_id, int(borrowed), context, time.time())).lastrowid
        event(con, lease_id, "run-created", run_id=run_id)
    return run_id


def run_finished(con, run_id, outcome):
    if outcome is None:
        outcome = {"reason": "unknown", "exit_code": None, "signal": None,
                   "runtime_seconds": None, "started_at": None}
    with tx(con):
        row = con.execute("SELECT lease_id, finished_at FROM lease_runs WHERE id=?", (run_id,)).fetchone()
        if row["finished_at"] is None:
            con.execute("UPDATE lease_runs SET started_at=?, finished_at=?, runtime_seconds=?, reason=?, "
                        "exit_code=?, signal=? WHERE id=?",
                        (outcome["started_at"], time.time(), outcome["runtime_seconds"], outcome["reason"],
                         outcome["exit_code"], outcome["signal"], run_id))
            event(con, row["lease_id"], "run-finished", run_id=run_id)


def history(con, limit=100):
    """Read stored facts without syncing devices, reaping leases or attempting cleanup."""
    with snapshot(con):
        leases = con.execute(
            "SELECT l.*, d.name, d.kind, d.native_id FROM leases l JOIN devices d ON d.id=l.device_id "
            "ORDER BY l.id DESC LIMIT ?", (limit,)).fetchall()
        if not leases:
            return []
        # The selected leases are the newest IDs. A lower bound uses the child indexes
        # without requiring one bind parameter per lease (the CLI allows up to 1000).
        oldest = leases[-1]["id"]
        runs_by_lease = defaultdict(list)
        for run in con.execute("SELECT * FROM lease_runs WHERE lease_id>=? ORDER BY lease_id, id", (oldest,)):
            runs_by_lease[run["lease_id"]].append(run)
        events_by_lease = defaultdict(list)
        for entry in con.execute(
                "SELECT lease_id, id, at, event, shutdown, run_id FROM lease_events "
                "WHERE lease_id>=? ORDER BY lease_id, id", (oldest,)):
            item = dict(entry)
            lease_id = item.pop("lease_id")
            events_by_lease[lease_id].append(item)
    now, deadline = time.time(), time.monotonic() + 1
    records = []
    def liveness(pid, start):
        remaining = deadline - time.monotonic()
        value = alive(pid, start, timeout=min(.2, remaining)) if pid and remaining > 0 else None
        return {True: "alive", False: "dead", None: "unknown"}[value]
    for row in leases:
        context = json.loads(row["context"]) if row["context"] else None
        if context:
            context["liveness"] = liveness(context["pid"], context["pid_start"])
        runs = []
        for r in runs_by_lease.get(row["id"], ()):
            run = dict(r)
            run["context"] = json.loads(run["context"])
            run["context"]["liveness"] = liveness(run["context"]["pid"], run["context"]["pid_start"])
            run["borrowed"] = bool(run["borrowed"])
            run["reason"] = run["reason"] or "unknown"
            runs.append(run)
        records.append({"id": row["id"], "holder": row["holder"], "name": row["name"],
                        "kind": row["kind"], "native_id": row["native_id"],
                        "acquired_at": row["acquired_at"], "expires_at": row["expires_at"],
                        "released_at": row["released_at"], "end_reason": row["end_reason"],
                        "wait_seconds": row["wait_seconds"],
                        "runtime_seconds": next((r["runtime_seconds"] for r in runs if not r["borrowed"]), None),
                        "runs": runs,
                        "lease_seconds": max(0, (row["released_at"] or now) - row["acquired_at"]),
                        "context": context, "owner_pid": row["pid"],
                        "owner_liveness": liveness(row["pid"], row["pid_start"]),
                        "cleanup_pending": bool(row["cleanup_pending"]),
                        "events": events_by_lease[row["id"]]})
    return records


class NoMatch(Exception):
    """No device in the pool fits the request; the agent may ask for one to be created."""


class Timeout(Exception):
    pass


class BadRequest(Exception):
    pass


@dataclass
class Spec:
    kind: str
    profile: str | None = None  # "phone", "tablet" or a part of the device name
    os: str | None = None
    device: str | None = None   # exact name or native id


def matches(dev, spec: Spec) -> bool:
    if spec.device and spec.device not in (dev["name"], dev["native_id"]):
        return False
    if spec.profile:
        if spec.profile in ("phone", "tablet"):
            if dev["profile"] != spec.profile:
                return False
        elif spec.profile.lower() not in dev["name"].lower():
            return False
    if spec.os and not (dev["os"] == spec.os or dev["os"].startswith(spec.os + ".")):
        return False
    return True


def process_info(pid, timeout=.2):
    """OS ancestry and birth identity; an unavailable observation is never proof of death."""
    try:
        out = subprocess.run(["ps", "-p", str(pid), "-o", "ppid=", "-o", "lstart=", "-o", "stat="],
                             capture_output=True, text=True, timeout=timeout,
                             env={**os.environ, "LC_ALL": "C", "TZ": "UTC"})
        words = out.stdout.split()
        if out.returncode or len(words) != 7:
            return None
        return int(words[0]), " ".join(words[1:6]), words[6]
    except (OSError, ValueError, subprocess.TimeoutExpired):
        return None


def alive(pid, start=None, timeout=.2) -> bool | None:
    if not pid:
        return True
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return None
    if start is None:
        return None
    info = process_info(pid, timeout=timeout)
    if info is None:
        return None
    return info[1] == start and not info[2].startswith("Z")


def inherited(con, spec: Spec) -> dict:
    """Only a verified live run ancestor may lend its active compatible lease."""
    reason = "the id does not identify a live compatible ancestor run"
    try:
        lease_id = int(os.environ["DEVLEASE_LEASE"])
        row = con.execute("SELECT * FROM leases WHERE id=?", (lease_id,)).fetchone()
        if not row or not row["run_owner"] or not row["pid_start"] or not row["pid"]:
            raise ValueError(reason)
        pid, seen = os.getppid(), set()
        deadline = time.monotonic() + 1
        for _ in range(128):
            if pid <= 1 or pid in seen or time.monotonic() >= deadline:
                break
            seen.add(pid)
            info = process_info(pid, timeout=max(.001, min(.2, deadline - time.monotonic())))
            if info is None or info[2].startswith("Z"):
                break
            if pid == row["pid"] and info[1] == row["pid_start"]:
                # All OS observations happen outside the common writer lock. Recheck the
                # current registry state afterwards so release/expiry cannot authorize reuse.
                with tx(con):
                    current = con.execute(
                        "SELECT l.*, d.kind, d.native_id, d.name, d.profile, d.os, d.present "
                        "FROM leases l JOIN devices d ON d.id=l.device_id WHERE l.id=?", (lease_id,)).fetchone()
                    if (current and current["run_owner"] and current["pid"] == pid
                            and current["pid_start"] == info[1] and current["released_at"] is None
                            and current["expires_at"] > time.time() and current["present"]
                            and current["kind"] == spec.kind and matches(current, spec)):
                        return lease_view(con, lease_id)
                break
            pid = info[0]
    except (ValueError, KeyError, OverflowError):
        pass
    raise BadRequest(f"INHERITED_LEASE_REFUSED: {reason}; no queue or device action was started. "
                     "Next: return to the owning run and check devlease status --json; if it ended "
                     "or the request differs, start a separate top-level run after leaving its environment.")


def _android_ports(con, backend, found, locks):
    registered = {row["native_id"]: row for row in con.execute(
        "SELECT id, native_id, port FROM devices WHERE kind='android' AND port IS NOT NULL")}
    busy = {r[0] for r in con.execute("SELECT device_id FROM leases WHERE released_at IS NULL OR cleanup_pending=1")}
    candidates = {}
    for native_id, row in registered.items():
        if native_id in found or row["id"] in busy:
            continue
        if locks.enter_context(device_lock(row["id"])) is not None and not backends.owned_groups(row["id"]):
            candidates[row["port"]] = row["id"]
    # A port released on an earlier scan may now belong to an external emulator.
    # Check every prospective assignment outside SQLite, then recheck reservations in tx.
    check = set(candidates)
    if found.keys() - registered.keys():
        check.update(set(range(5554, 5700, 2)) - {row["port"] for row in registered.values()})
    idle = backend.idle_ports(check) if check else set()
    return [(candidates[p], p) for p in idle if p in candidates], sorted(idle)


def sync(con, kind: str, force=False, backend=None) -> float:
    """Mirror the devices the system has into the registry (at most once a minute)."""
    key = f"synced_{kind}"
    row = con.execute("SELECT value FROM settings WHERE key=?", (key,)).fetchone()
    if row and not force and time.time() - float(row["value"]) < 60:
        return float(row["value"]) + 60
    backend = backend or backends.get(kind)
    return register_devices(con, backend, backend.list_devices())


def register_devices(con, backend, inventory):
    """Mirror an already collected platform inventory and return the next scan deadline.

    Unlike ``sync``, this function neither consults the discovery cache nor
    calls ``list_devices``. The service can therefore use one observation for
    registration and power state. Probe Android port availability before the
    write transaction, then recheck reservations while assigning ports. Retain
    absent devices for lease history and reconcile pending creations by ID.
    The returned wall-clock time is shared with the CLI's discovery cache.
    """
    kind = backend.kind
    key = f"synced_{kind}"
    found = {d["native_id"]: d for d in inventory}
    with contextlib.ExitStack() as locks:
        freed, idle = _android_ports(con, backend, found, locks) if kind == "android" else ([], [])
        with tx(con):
            con.executemany(
                "UPDATE devices SET port=NULL WHERE id=? AND port=? AND NOT EXISTS "
                "(SELECT 1 FROM leases WHERE device_id=devices.id AND (released_at IS NULL OR cleanup_pending=1))",
                freed)
            existing = {row["native_id"]: row for row in con.execute(
                "SELECT id, native_id, port, present FROM devices WHERE kind=?", (kind,))}
            used = {row["port"] for row in existing.values() if row["port"] is not None}
            available = (p for p in idle if p not in used)
            for native_id, d in found.items():
                old = existing.pop(native_id, None)
                port = old["port"] if old else None
                if kind == "android" and port is None:
                    port = next(available, None)
                    if port is None:
                        # Do not roll back discovery of unrelated, usable AVDs.
                        # Devices without a verified port stay absent until the next scan.
                        if not used and not idle:
                            raise backends.BackendError("no free Android emulator ports")
                        continue
                con.execute("INSERT INTO devices(kind,native_id,name,profile,os,port) VALUES(?,?,?,?,?,?) "
                            "ON CONFLICT(kind,native_id) DO UPDATE SET name=excluded.name, profile=excluded.profile, "
                            "os=excluded.os, port=excluded.port, present=1",
                            (kind, native_id, d["name"], d["profile"], d["os"], port))
            con.executemany("UPDATE devices SET present=0 WHERE id=?",
                            ((row["id"],) for row in existing.values() if row["present"]))
            synced = time.time()
            # Creation and discovery are separate operations. Recover an already-created
            # device on a later scan without ever issuing a second create command.
            con.execute("UPDATE requests SET status='created', result='ok', decided_at=? "
                        "WHERE kind=? AND status='approved' AND created_native_id IN "
                        "(SELECT native_id FROM devices WHERE kind=? AND present=1)", (synced, kind, kind))
            con.execute("INSERT OR REPLACE INTO settings(key, value) VALUES(?,?)", (key, str(synced)))
            return synced + 60


def holder_states(con, budget=1):
    """Gather bounded process evidence before entering a registry write transaction."""
    deadline = time.monotonic() + budget
    result = {}
    for row in con.execute("SELECT id, pid, pid_start FROM leases WHERE released_at IS NULL AND expires_at>?",
                           (time.time(),)).fetchall():
        remaining = deadline - time.monotonic()
        result[("lease", row["id"], row["pid"], row["pid_start"])] = (
            alive(row["pid"], row["pid_start"], timeout=min(.2, remaining)) if remaining > 0 else None)
    for row in con.execute("SELECT id, pid FROM waiters").fetchall():
        result[("waiter", row["id"], row["pid"])] = alive(row["pid"])
    return result


def reap(con, now: float, liveness) -> list:
    """End leases that ran out or whose holder process died. Call inside a transaction."""
    ended = []
    for lease in con.execute("SELECT l.*, d.kind, d.native_id, d.port FROM leases l JOIN devices d ON d.id=l.device_id "
                             "WHERE l.released_at IS NULL").fetchall():
        reason = "expired" if lease["expires_at"] <= now else None
        if not reason and liveness.get(("lease", lease["id"], lease["pid"], lease["pid_start"])) is False:
            reason = "holder-dead"
        if reason:
            con.execute("UPDATE leases SET released_at=?, end_reason=?, cleanup_pending=1 WHERE id=?",
                        (now, reason, lease["id"]))
            event(con, lease["id"], reason, at=now)
            ended.append(lease)
    for w in con.execute("SELECT id, pid FROM waiters").fetchall():
        if liveness.get(("waiter", w["id"], w["pid"])) is False:
            con.execute("DELETE FROM waiters WHERE id=?", (w["id"],))
    return ended


@contextlib.contextmanager
def device_lock(device_id, *, wait=0):
    """Never wait under the SQLite lock. Children inherit this lock during shutdown."""
    with open(state_dir() / f"device-{device_id}.lock", "a") as lock:
        deadline = time.monotonic() + wait
        while True:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if time.monotonic() >= deadline:
                    yield None
                    return
                time.sleep(.01)
        # Closing the descriptor (rather than LOCK_UN) also protects an orphaned backend
        # child that still holds its inherited descriptor after its cleaner was killed.
        yield lock.fileno()


def shutdown_all(con, ended=None, *, source, timeout=30, spec=None, force=False) -> set:
    """Retry due cleanups; only an explicit release bypasses the shared backoff."""
    deadline = time.monotonic() + timeout
    candidates = con.execute(
        "SELECT l.*, d.kind, d.native_id, d.name, d.profile, d.os, d.port FROM leases l "
        "JOIN devices d ON d.id=l.device_id WHERE l.cleanup_pending=1 AND l.cleanup_retry_at<=? ORDER BY l.id",
        (float("inf") if force else time.time(),)).fetchall()
    selected = None if ended is None else {r["id"] for r in ended}
    attempted = set()
    for candidate in candidates:
        if selected is not None and candidate["id"] not in selected:
            continue
        if spec and (candidate["kind"] != spec.kind or not matches(candidate, spec)):
            continue
        if time.monotonic() >= deadline:
            break
        with device_lock(candidate["device_id"]) as lock_fd:
            if lock_fd is None:
                continue
            with tx(con):
                lease = con.execute(
                    "SELECT l.*, d.kind, d.native_id, d.port FROM leases l "
                    "JOIN devices d ON d.id=l.device_id WHERE l.id=?", (candidate["id"],)).fetchone()
                if (not lease or not lease["cleanup_pending"] or lease["released_at"] is None
                        or (not force and lease["cleanup_retry_at"] > time.time())
                        or lease["device_id"] != candidate["device_id"]
                        or (lease["kind"], lease["native_id"], lease["port"]) !=
                        (candidate["kind"], candidate["native_id"], candidate["port"])
                        or con.execute("SELECT 1 FROM leases WHERE device_id=? AND released_at IS NULL",
                                       (lease["device_id"],)).fetchone()):
                    continue
            error = None
            attempted.add(lease["id"])
            try:
                backends.stop_owned(lease["device_id"], deadline)
                if lease["cleanup_shutdown"]:
                    backends.get(lease["kind"]).shutdown(lease, lock_fds=(lock_fd,),
                                                        timeout=max(.001, deadline - time.monotonic()))
            except Exception as e:
                error = str(e) or type(e).__name__
            failed = error is not None
            failures = lease["cleanup_failures"] + 1 if failed else 0
            now = time.time()
            retry_at = now + CLEANUP_DELAYS[min(failures, len(CLEANUP_DELAYS)) - 1] if failed else 0
            with tx(con):
                con.execute("UPDATE leases SET cleanup_pending=?, cleanup_error=?, cleanup_failures=?, "
                            "cleanup_retry_at=? WHERE id=? AND cleanup_pending=1",
                            (int(failed), error, failures, retry_at, lease["id"]))
                event(con, lease["id"], "cleanup-failed" if failed else "cleanup-completed", at=now, source=source)
            if failed:
                print(f"devlease: CLEANUP_PENDING: lease {lease['id']}, {lease['native_id']}: {error}. "
                      f"Fix the backend, then retry: devlease release {lease['id']}; "
                      "verify with devlease status --json", file=sys.stderr)
    return attempted


def _spec_of(w) -> Spec:
    return Spec(w["kind"], w["profile"], w["os"], w["device"])


def attempt(con, waiter_id, spec: Spec, ttl: float, holder: str, pid: int | None, note: str,
            *, run_owner=False, context=None, wait_started=None):
    """One try to take a device. Returns (lease row | None, waiter id, ended leases)."""
    liveness = holder_states(con)
    identity = process_info(pid) if pid else None
    now = time.time()
    with tx(con):
        ended = reap(con, now, liveness)
        present = con.execute("SELECT * FROM devices WHERE kind=? AND present=1 ORDER BY name", (spec.kind,)).fetchall()
        if not any(matches(d, spec) for d in present):
            raise NoMatch(f"no {spec.kind} device in the pool matches {spec}")
        if waiter_id is None:
            waiter_id = con.execute(
                "INSERT INTO waiters(kind, profile, os, device, holder, pid, note, since) VALUES(?,?,?,?,?,?,?,?)",
                (spec.kind, spec.profile, spec.os, spec.device, holder, os.getpid(), note, now)).lastrowid
        busy = {r["device_id"] for r in con.execute(
            "SELECT device_id FROM leases WHERE released_at IS NULL OR cleanup_pending=1")}
        if len(busy & {d["id"] for d in present}) < cfg(con, f"limit_{spec.kind}"):
            earlier = [_spec_of(w) for w in con.execute(
                "SELECT * FROM waiters WHERE kind=? AND id<? ORDER BY id", (spec.kind, waiter_id))]
            for d in present:
                if d["id"] in busy or not matches(d, spec):
                    continue
                if any(matches(d, e) for e in earlier):
                    continue  # someone who came first can use this device
                with device_lock(d["id"]) as lock_fd:
                    if lock_fd is None:
                        continue
                    if backends.owned_busy(d["id"]):
                        continue
                    lease_id = con.execute(
                        "INSERT INTO leases(device_id, lease_port, holder, pid, note, acquired_at, expires_at, pid_start, "
                        "run_owner, wait_seconds, context) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
                        (d["id"], d["port"], holder, pid, note, now, now + ttl,
                         identity[1] if identity else None, int(run_owner),
                         max(0, time.monotonic() - wait_started) if wait_started is not None else None,
                         json.dumps(context) if context else None)).lastrowid
                    event(con, lease_id, "acquired", at=now)
                    # A dashboard can miss a whole lease while hidden. Keep one marker per
                    # device instead of scanning retained history on every state read.
                    con.execute("INSERT OR REPLACE INTO settings(key,value) VALUES(?,?)",
                                (f"last_lease_{d['id']}", str(lease_id)))
                    con.execute("DELETE FROM waiters WHERE id=?", (waiter_id,))
                    return lease_view(con, lease_id), waiter_id, ended
        return None, waiter_id, ended


def verify_android_assignment(con, lease_id):
    """Check outside the writer transaction, after reserving the device but before publishing it."""
    device = con.execute("SELECT d.* FROM devices d JOIN leases l ON l.device_id=d.id WHERE l.id=?",
                         (lease_id,)).fetchone()
    try:
        backends.get("android").verify_assignment(device)
    except BaseException:
        # This reservation has not reached the caller yet. Unwind even on cancellation,
        # without shutting down an emulator whose identity could not be established.
        release(con, lease_id, shutdown=False, source="assignment")
        raise
    if not con.execute("SELECT 1 FROM leases WHERE id=? AND released_at IS NULL AND expires_at>?",
                       (lease_id, time.time())).fetchone():
        raise backends.BackendError("lease ended during Android device verification")


def lease_view(con, lease_id: int) -> dict:
    # Older clients omit lease_port. Only an active lease still pins the device's current port.
    row = con.execute("SELECT l.*, d.kind, d.native_id, d.name, d.profile, d.os, "
                      "COALESCE(l.lease_port, CASE WHEN l.released_at IS NULL THEN d.port END) AS port FROM leases l "
                      "JOIN devices d ON d.id=l.device_id WHERE l.id=?", (lease_id,)).fetchone()
    if not row:
        raise BadRequest(f"no lease {lease_id}")
    backend = backends.get(row["kind"])
    return {"lease": row["id"], "kind": row["kind"], "device": row["name"], "id": row["native_id"],
            "serial": backend.serial(row) if row["kind"] != "android" or row["port"] is not None else None,
            "profile": row["profile"], "os": row["os"],
            "expires_at": row["expires_at"], "holder": row["holder"], "released_at": row["released_at"],
            "end_reason": row["end_reason"], "cleanup_pending": bool(row["cleanup_pending"]),
            "cleanup_error": row["cleanup_error"]}


def waiting_message(con, spec: Spec) -> str:
    rows = con.execute(
        "SELECT l.holder, l.note, l.expires_at, d.name FROM leases l JOIN devices d ON d.id=l.device_id "
        "WHERE l.released_at IS NULL AND d.kind=? ORDER BY l.expires_at", (spec.kind,)).fetchall()
    lines = [f"devlease: no free {spec.kind} device for {spec}, waiting"]
    for r in rows:
        left = max(0, int(r["expires_at"] - time.time()))
        lines.append(f"devlease:   {r['name']}: held by {r['holder']} for another {left}s: {r['note']}")
    return "\n".join(lines)


def check_ttl(con, ttl: float) -> None:
    limit = cfg(con, "max_ttl")
    if not math.isfinite(ttl) or ttl <= 0 or ttl > limit:
        raise BadRequest(f"--ttl must be between 1s and {limit}s (the machine-wide cap), got {ttl}s")


def renew(con, lease_id: int, ttl: float) -> dict:
    check_ttl(con, ttl)
    liveness = holder_states(con)
    now = time.time()
    with tx(con):
        reap(con, now, liveness)
        row = con.execute("SELECT * FROM leases WHERE id=?", (lease_id,)).fetchone()
        valid = row and row["released_at"] is None
        if valid:
            con.execute("UPDATE leases SET expires_at=? WHERE id=?", (now + ttl, lease_id))
            event(con, lease_id, "renewed", at=now)
    if not valid:
        raise BadRequest(f"lease {lease_id} is not active (expired or released)")
    return lease_view(con, lease_id)


def release(con, lease_id: int, shutdown=True, *, source="release") -> dict:
    now = time.time()
    with tx(con):
        row = con.execute("SELECT l.*, d.kind, d.native_id, d.port FROM leases l JOIN devices d ON d.id=l.device_id "
                          "WHERE l.id=?", (lease_id,)).fetchone()
        if not row:
            raise BadRequest(f"no lease {lease_id}")
        if row["released_at"] is None:
            con.execute("UPDATE leases SET released_at=?, end_reason='released', cleanup_pending=?, "
                        "cleanup_shutdown=? WHERE id=?",
                        (now, int(shutdown or bool(backends.owned_groups(row["device_id"]))),
                         int(shutdown), lease_id))
            event(con, lease_id, "released", at=now, shutdown=shutdown)
        elif not shutdown and row["cleanup_pending"]:
            raise BadRequest("cleanup already started; --keep-booted cannot cancel it")
    shutdown_all(con, [row], source=source, force=source in ("release", "web"))
    return lease_view(con, lease_id)


def maintain(con, *, source):
    """Expire abandoned leases and retry shutdown independently of dashboard reads."""
    # Idle servers need no writer lock. New arrivals are checked on the next pass.
    if con.execute("SELECT 1 FROM leases WHERE released_at IS NULL UNION ALL SELECT 1 FROM waiters LIMIT 1").fetchone():
        liveness = holder_states(con)
        with tx(con):
            reap(con, time.time(), liveness)
    shutdown_all(con, source=source)
    retention.prune_if_due(con)


def requests(con):
    return [dict(r) for r in con.execute(
        "SELECT id,kind,name,profile,os,image,holder,reason,status,result,created_at,decided_at "
        "FROM requests ORDER BY id DESC LIMIT 30")]


def state(con) -> dict:
    """Read one consistent registry snapshot, without reaping or starting cleanup."""
    from . import controls
    with snapshot(con):
        now = time.time()
        runtime = {kind: controls.cached(con, kind) for kind in KINDS}
        devices = []
        rows = con.execute(
            "SELECT d.*, CAST(last.value AS INTEGER) AS last_lease_id, "
            "l.id AS lease_id, l.holder, l.pid, l.note, l.acquired_at, l.expires_at, "
            "l.released_at, l.end_reason, l.pid_start, l.run_owner, l.cleanup_pending, l.cleanup_shutdown, "
            "l.cleanup_error, l.wait_seconds, l.context FROM devices d LEFT JOIN ("
            "SELECT device_id, MAX(id) AS lease_id FROM leases WHERE released_at IS NULL OR cleanup_pending=1 "
            "GROUP BY device_id) busy ON busy.device_id=d.id LEFT JOIN leases l ON l.id=busy.lease_id "
            "LEFT JOIN settings last ON last.key='last_lease_' || d.id "
            "WHERE d.present=1 ORDER BY d.kind, d.name")
        for row in rows:
            device = {k: row[k] for k in ("id", "kind", "native_id", "name", "profile", "os", "port",
                                          "present", "last_lease_id")}
            device["serial"] = backends.get(row["kind"]).serial(device)
            lease = None
            if row["lease_id"] is not None:
                lease = {k: row[k] for k in ("holder", "pid", "note", "acquired_at", "expires_at", "released_at",
                                             "end_reason", "pid_start", "run_owner", "cleanup_shutdown",
                                             "cleanup_error", "wait_seconds", "context")}
                lease.update(id=row["lease_id"], device_id=row["id"], cleanup_pending=bool(row["cleanup_pending"]))
            device["lease"] = lease
            device["runtime"] = controls.view(runtime[row["kind"]], row["native_id"], now)
            device["runtime"]["serial"] = (
                f"emulator-{device['runtime']['port']}" if row["kind"] == "android"
                and device["runtime"]["state"] == "running" else
                row["native_id"] if row["kind"] == "ios" and device["runtime"]["state"] == "running" else None)
            devices.append(device)
        return {
            "now": now,
            "devices": devices,
            "waiters": [dict(w) for w in con.execute("SELECT * FROM waiters ORDER BY id")],
            "requests": requests(con),
            "history": [dict(r) for r in con.execute(
                "SELECT l.id, l.holder, l.note, l.acquired_at, l.released_at, l.end_reason, d.name FROM leases l "
                "JOIN devices d ON d.id=l.device_id WHERE l.released_at IS NOT NULL ORDER BY l.id DESC LIMIT 20")],
            "limits": {k: cfg(con, k) for k in ("max_ttl", "limit_ios", "limit_android")},
        }


# --- creation requests ------------------------------------------------------

def _norm(text: str) -> str:
    return re.sub(r"[\s_\-]+", " ", text.lower()).strip()


def request_device(con, kind: str, name: str, profile: str, os_version: str, holder: str, reason: str,
                   image: str = "") -> dict:
    """An agent asks for a device that is not in the pool. Returns the request, or the existing device."""
    retention.prune_if_due(con)
    sync(con, kind)
    for d in con.execute("SELECT * FROM devices WHERE kind=? AND present=1", (kind,)):
        if d["name"] == name:
            return {"status": "exists", "device": d["name"], "id": d["native_id"]}
        same_model = (_norm(d["name"]) == _norm(profile) if kind == "ios"
                      else _norm(profile) in _norm(d["name"]))
        if same_model and (not os_version or matches(d, Spec(kind, None, os_version))):
            return {"status": "exists", "device": d["name"], "id": d["native_id"]}
    with tx(con):
        req = con.execute("SELECT id FROM requests WHERE kind=? AND name=? AND status IN ('pending','approved')",
                          (kind, name)).fetchone()
        if req:
            return {"status": "pending", "request": req["id"]}
        count = con.execute("SELECT COUNT(*) FROM devices WHERE kind=? AND present=1", (kind,)).fetchone()[0]
        free_gb = shutil.disk_usage(os.path.expanduser("~")).free / 1e9
        auto = count < cfg(con, f"max_devices_{kind}") and free_gb >= cfg(con, "min_free_gb")
        req_id = con.execute(
            "INSERT INTO requests(kind, name, profile, os, image, holder, reason, status, created_at) "
            "VALUES(?,?,?,?,?,?,?,?,?)",
            (kind, name, profile, os_version, image, holder, reason, "pending", time.time())).lastrowid
    if auto:
        return decide(con, req_id, approve=True)
    return {"status": "pending", "request": req_id,
            "note": "the pool is at its size limit or the disk is nearly full: a human must approve it"}


def decide(con, req_id: int, approve: bool) -> dict:
    with tx(con):
        req = con.execute("SELECT * FROM requests WHERE id=?", (req_id,)).fetchone()
        if not req:
            raise BadRequest(f"no request {req_id}")
        registering = req["status"] == "approved" and req["created_native_id"] is not None and approve
        if req["status"] != "pending" and not registering:
            return {"status": req["status"], "request": req_id, "result": req["result"]}
        if not approve:
            con.execute("UPDATE requests SET status='rejected', decided_at=? WHERE id=?", (time.time(), req_id))
            return {"status": "rejected", "request": req_id}
        if not registering:
            con.execute("UPDATE requests SET status='approved', decided_at=? WHERE id=?", (time.time(), req_id))
    if not registering:
        try:
            native_id = backends.get(req["kind"]).create(req["name"], req["profile"], req["os"], req["image"])
        except Exception as e:
            with tx(con):
                con.execute("UPDATE requests SET status='failed', result=?, decided_at=? WHERE id=?",
                            (str(e), time.time(), req_id))
            return {"status": "failed", "request": req_id, "error": str(e)}
        with tx(con):
            con.execute("UPDATE requests SET created_native_id=?, result='registration pending' WHERE id=?",
                        (native_id, req_id))
    try:
        sync(con, req["kind"], force=True)
    except (backends.BackendError, OSError, ValueError) as e:
        with tx(con):
            con.execute("UPDATE requests SET result=? WHERE id=? AND status='approved'",
                        (f"registration pending: {e}", req_id))
    current = con.execute("SELECT status, result, name, created_native_id FROM requests WHERE id=?",
                          (req_id,)).fetchone()
    if current["status"] != "created":
        return {"status": current["status"], "request": req_id, "result": current["result"]}
    return {"status": "created", "request": req_id, "device": current["name"], "id": current["created_native_id"]}
