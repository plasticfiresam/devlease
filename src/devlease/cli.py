"""Command line: acquire, run, release, renew, status, request-device, config, serve, service, hook."""
import argparse
import json
import math
import os
import selectors
import signal
import sqlite3
import subprocess
import sys
import time

from . import backends, pool, retention
from .db import DEFAULTS, connect, tx

EXIT_TIMEOUT = 75   # same code as `heavy`: the wait ran out
EXIT_NO_MATCH = 3


def parse_duration(text: str) -> float:
    units = {"s": 1, "m": 60, "h": 3600}
    text = text.strip()
    if text and text[-1] in units:
        return float(text[:-1]) * units[text[-1]]
    return float(text)


def holder_name() -> str:
    return os.environ.get("DEVLEASE_HOLDER") or os.getcwd()


def emit(data) -> None:
    print(json.dumps(data, ensure_ascii=False))


def add_spec(p, need_ttl=True):
    p.add_argument("--kind", required=True, choices=pool.KINDS)
    p.add_argument("--profile", help="phone, tablet, or a part of the device name")
    p.add_argument("--os", help="iOS version such as 27.0, or Android API level such as 35")
    p.add_argument("--device", help="exact device name or id")
    p.add_argument("--ttl", required=need_ttl, help="how long you need it, e.g. 20m (at most the machine cap)")
    p.add_argument("--wait", default="20m", help="how long to wait for a free device (default 20m)")
    p.add_argument("--note", default="", help="what the device is for, shown to the others who wait")


def acquire(con, args, pid, *, run_owner=False):
    spec = pool.Spec(args.kind, args.profile, args.os, args.device)
    ttl = parse_duration(args.ttl)
    pool.check_ttl(con, ttl)
    wait = parse_duration(args.wait)
    if not math.isfinite(wait) or wait < 0:
        raise pool.BadRequest("--wait must be a finite nonnegative duration")
    if pid is not None and pid <= 0:
        raise pool.BadRequest("--pid must be a positive process id")
    retention.prune_if_due(con)
    pool.sync(con, args.kind)
    context = pool.launch_context()
    wait_started = time.monotonic()
    deadline = wait_started + wait
    waiter, told = None, False
    tried_cleanup = set()
    try:
        while True:
            lease, waiter, ended = pool.attempt(con, waiter, spec, ttl, holder_name(), pid, args.note,
                                              run_owner=run_owner, context=context, wait_started=wait_started)
            if lease:
                waiter = None
                if args.kind == "android" and not args.boot:
                    pool.verify_android_assignment(con, lease["lease"])
                return lease
            remaining = deadline - time.monotonic()
            pending = [r for r in con.execute(
                "SELECT id FROM leases WHERE cleanup_pending=1 AND cleanup_retry_at<=?", (time.time(),))
                if r["id"] not in tried_cleanup]
            if remaining > 0 and pending:
                attempted = pool.shutdown_all(con, pending, source="acquire", timeout=min(30, remaining), spec=spec)
                tried_cleanup.update(attempted)
                if attempted:
                    continue
            if time.monotonic() >= deadline:
                raise pool.Timeout(f"no {args.kind} device became free in {args.wait}")
            if not told:
                print(pool.waiting_message(con, spec), file=sys.stderr, flush=True)
                told = True
            time.sleep(min(.1, max(0, deadline - time.monotonic())))
    finally:
        if waiter is not None:
            with tx(con):
                con.execute("DELETE FROM waiters WHERE id=?", (waiter,))


def boot(con, lease):
    row = con.execute("SELECT d.* FROM leases l JOIN devices d ON d.id=l.device_id WHERE l.id=?",
                      (lease["lease"],)).fetchone()
    with pool.device_lock(row["id"]) as lock_fd:
        if lock_fd is None:
            raise backends.BackendError("device operation still in progress; inspect devlease status --json")
        active = con.execute("SELECT * FROM leases WHERE id=? AND released_at IS NULL AND expires_at>?",
                             (lease["lease"], time.time())).fetchone()
        if not active:
            raise backends.BackendError("lease ended before boot; acquire again")
        try:
            backends.get(lease["kind"]).boot(row, lock_fd=lock_fd,
                                             timeout=min(300, active["expires_at"] - time.time()))
        except backends.BackendError:
            with tx(con):
                pool.event(con, lease["lease"], "boot-failed")
            raise
        if not con.execute("SELECT 1 FROM leases WHERE id=? AND released_at IS NULL AND expires_at>?",
                           (lease["lease"], time.time())).fetchone():
            raise backends.BackendError("lease ended during boot; acquire again")
        with tx(con):
            pool.event(con, lease["lease"], "boot-completed")


def cmd_acquire(args) -> int:
    con = connect()
    lease = acquire(con, args, args.pid)
    if args.boot:
        try:
            boot(con, lease)
        except backends.BackendError as e:
            pool.release(con, lease["lease"], source="boot-failed")
            print(f"devlease: could not boot {lease['device']}: {e}", file=sys.stderr)
            return 1
    emit(lease)
    return 0


class RunInterrupted(BaseException):
    def __init__(self, signum):
        self.signum = signum


def supervise(command, owner_fd, deadline, label, token_fd, result_fd=None):
    """Own only this command's process group, even when the CLI owner is killed outright.

    The private pipe closes on owner death (also SIGKILL). This small separate process can then
    terminate and reap the command; it has no registry write or device shutdown responsibilities.
    """
    interrupted = 0

    def stop(signum, _frame):
        nonlocal interrupted
        interrupted = signum

    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, stop)
    selector = selectors.DefaultSelector()
    selector.register(owner_fd, selectors.EVENT_READ)
    child = None
    orphaned = False
    detached = False
    code = 1
    reason, signum, started_at, started = "unknown", None, None, None
    try:
        # There is no command until its owner has published the private group token.
        if os.read(owner_fd, 1) != b"S" or interrupted:
            reason, signum, code = "owner-disconnected", interrupted or None, 125
            return 125
        if time.monotonic() >= deadline:
            print(f"devlease: {label} lease ran out, stopping the command", file=sys.stderr)
            reason, code = "expired", 124
            return 124
        child = subprocess.Popen(command, pass_fds=(token_fd,))
        started_at, started = time.time(), time.monotonic()
        readable = selector.select(timeout=0)
        while True:
            result = child.poll()
            if interrupted:
                code = 128 + interrupted
                reason, signum = "interrupted", interrupted
                break
            if readable:
                message = os.read(owner_fd, 1)
                detached = message == b"D" and label == "startup"
                orphaned = not message
                code = 0 if detached else 125
                reason = "detached" if detached else "owner-disconnected"
                break
            if result is not None:
                code = result if result >= 0 else 128 - result
                reason = "command-exited" if result >= 0 else "command-signaled"
                signum = -result if result < 0 else None
                break
            if time.monotonic() >= deadline:
                print(f"devlease: {label} lease ran out, stopping the command", file=sys.stderr)
                code = 124
                reason = "expired"
                break
            readable = selector.select(timeout=min(.05, max(0, deadline - time.monotonic())))
    except OSError as e:
        print(f"devlease: {e}", file=sys.stderr)
        code = 127
        reason = "startup-error"
    finally:
        # A small typed result goes to the owning CLI, never child output or command text.
        if result_fd is not None:
            try:
                os.write(result_fd, json.dumps({"reason": reason, "exit_code": code, "signal": signum,
                         "runtime_seconds": time.monotonic() - started if started is not None else None,
                         "started_at": started_at}).encode())
            except OSError:
                pass
            finally:
                os.close(result_fd)
        if child and not detached:
            # The supervisor and command share one private session/group. Its owner can
            # kill that whole group even if this supervisor was killed first.
            try:
                os.killpg(os.getpgrp(), interrupted or signal.SIGTERM)
            except ProcessLookupError:
                pass
            try:
                child.wait(timeout=.5)
            except subprocess.TimeoutExpired:
                pass
            if orphaned:
                os.killpg(os.getpgrp(), signal.SIGKILL)
            # The live owner sends the final KILL before reaping this group leader.
        selector.close()
        os.close(owner_fd)
        os.close(token_fd)
    return code


def cmd_run(args) -> int:
    """Borrow a verified ancestor lease, or own one until this command tree finishes."""
    if not args.command:
        print("devlease: run needs a command after --", file=sys.stderr)
        return 2
    con = None
    lease, child = None, None
    borrowed = "DEVLEASE_LEASE" in os.environ

    def stop(signum, _frame):
        raise RunInterrupted(signum)

    previous = {sig: signal.signal(sig, stop) for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP)}
    code = None
    run_id, outcome = None, None
    try:
        con = connect()
        ttl = parse_duration(args.ttl)
        pool.check_ttl(con, ttl)
        lease = (pool.inherited(con, pool.Spec(args.kind, args.profile, args.os, args.device)) if borrowed
                 else acquire(con, args, os.getpid(), run_owner=True))
        run_id = pool.run_created(con, lease["lease"], borrowed)
        deadline = min(time.monotonic() + ttl, time.monotonic() + lease["expires_at"] - time.time())
        if borrowed and "DEVLEASE_RUN_DEADLINE" in os.environ:
            try:
                inherited_deadline = float(os.environ["DEVLEASE_RUN_DEADLINE"])
            except ValueError:
                inherited_deadline = float("nan")
            if not math.isfinite(inherited_deadline):
                raise pool.BadRequest("INHERITED_LEASE_REFUSED: invalid enclosing run deadline; "
                                      "Next: return to the owning run")
            deadline = min(deadline, inherited_deadline)
        env = {**os.environ, "DEVLEASE_DEVICE": lease["id"], "DEVLEASE_SERIAL": lease["serial"],
               "DEVLEASE_LEASE": str(lease["lease"]), "DEVLEASE_RUN_DEADLINE": str(deadline)}
        if args.boot and not borrowed:
            boot(con, lease)
        device_id = con.execute("SELECT device_id FROM leases WHERE id=?", (lease["lease"],)).fetchone()[0]
        with pool.device_lock(device_id, wait=min(1, max(0, deadline - time.monotonic()))) as lock_fd:
            if lock_fd is None:
                raise backends.BackendError("device operation still in progress; inspect devlease status --json")
            child = backends.OwnedProcess(args.command, device_id, deadline, env=env)
            with tx(con):
                if not con.execute("SELECT 1 FROM leases WHERE id=? AND released_at IS NULL AND expires_at>?",
                                   (lease["lease"], time.time())).fetchone():
                    raise backends.BackendError("lease ended before command startup; acquire again")
                child.start()
        while not child.exited() and time.monotonic() < deadline:
            time.sleep(min(.02, max(0, deadline - time.monotonic())))
        if not child.exited():
            print(f"devlease: lease {lease['lease']} ran out, stopping the command", file=sys.stderr)
            code = 124
            outcome = {"reason": "expired", "exit_code": 124, "signal": None}
    except RunInterrupted as e:
        code = 128 + e.signum
        outcome = {"reason": "interrupted", "exit_code": code, "signal": e.signum}
        if child and not child.exited():
            try:
                # Popen.send_signal() polls and can reap the leader before group cleanup.
                os.kill(child.process.pid, e.signum)
            except ProcessLookupError:
                pass
            except PermissionError:
                if not child.exited():
                    raise
    except backends.BackendError as e:
        code = 1
        outcome = {"reason": "startup-error", "exit_code": code, "signal": None}
        target = lease["device"] if lease else args.kind
        action = "boot" if args.boot and lease else "start device work for"
        print(f"devlease: could not {action} {target}: {e}", file=sys.stderr)
    finally:
        # Repeated signals must not interrupt release between marking and reserving cleanup.
        for sig in previous:
            signal.signal(sig, signal.SIG_IGN)
        try:
            if child:
                # Let signal/owner-pipe cleanup finish, retaining the unreaped group leader.
                if child.pipe is not None:
                    os.close(child.pipe)
                    child.pipe = None
                deadline = time.monotonic() + 2
                while not child.exited() and time.monotonic() < deadline:
                    time.sleep(.01)
                # Cleanup holds this same lock, so it cannot act on a stale process record
                # after we reap the supervisor and allow its numeric PID to be reused.
                with pool.device_lock(device_id, wait=30) as lock_fd:
                    if lock_fd is None:
                        raise backends.BackendError("owned process cleanup is still locked; retry release")
                    result = child.finish()
                if code is None:
                    code = result
            if run_id is not None:
                detail = child.outcome if child else None
                if outcome:
                    detail = {"started_at": detail["started_at"] if detail else None,
                              "runtime_seconds": detail["runtime_seconds"] if detail else None, **outcome}
                pool.run_finished(con, run_id, detail)
            if lease and not borrowed:
                result = pool.release(con, lease["lease"], source="run")
                if result["cleanup_pending"] and code == 0:
                    code = 1
        finally:
            for sig, handler in previous.items():
                signal.signal(sig, handler)
    return code if code >= 0 else 128 - code


def cmd_release(args) -> int:
    con = connect()
    result = pool.release(con, args.lease, shutdown=not args.keep_booted)
    emit(result)
    if result["cleanup_pending"] and not result["cleanup_error"]:
        print(f"devlease: CLEANUP_PENDING: device operation for lease {args.lease} is still in progress. "
              f"Let it finish, then retry devlease release {args.lease} and devlease status --json.", file=sys.stderr)
    return 1 if result["cleanup_pending"] else 0


def cmd_renew(args) -> int:
    emit(pool.renew(connect(), args.lease, parse_duration(args.ttl)))
    return 0


def cmd_status(args) -> int:
    con = connect()
    for kind in pool.KINDS:
        try:
            pool.sync(con, kind)
        except backends.BackendError:
            pass
    pool.maintain(con, source="status")
    state = pool.state(con)
    if args.json:
        emit(state)
        return 0
    for d in state["devices"]:
        l = d["lease"]
        who = "free"
        if l:
            if l["cleanup_pending"]:
                who = (f"cleanup pending for lease #{l['id']}: {l['cleanup_error'] or 'shutdown in progress'}; "
                       f"Next: devlease release {l['id']}, then devlease status --json")
            else:
                minutes, seconds = divmod(max(0, int(l["expires_at"] - state["now"])), 60)
                who = f"lease #{l['id']} held by {l['holder']} for another {minutes}m {seconds}s: {l['note']}"
        print(f"{d['kind']:8}{d['name']:34}{d['os']:6}{who}")
    for w in state["waiters"]:
        print(f"waiting: {w['kind']} {w['profile'] or ''} {w['os'] or ''} - {w['holder']}: {w['note']}")
    return 0


def cmd_apps(args) -> int:
    from . import controls
    con = connect()
    device_id = controls.exact_device(con, args.kind, args.device)
    if args.action == "uninstall":
        result = controls.operate(con, device_id, "uninstall", app_id=args.app_id, confirm=args.yes)
        emit(result)
    else:
        result = controls.operate(con, device_id, "apps")
        if args.json:
            emit(result)
        else:
            for app in result["apps"]:
                print(f"{app['type']:8} {app['id']}  {app['name'] or ''}")
    return 0


def cmd_history(args) -> int:
    if not 1 <= args.limit <= 1000:
        raise pool.BadRequest("--limit must be between 1 and 1000")
    records = pool.history(connect(), args.limit)
    if args.json:
        emit(records)
    else:
        for row in records:
            print(f"#{row['id']} {row['kind']} {row['name']} holder={row['holder']} "
                  f"end={row['end_reason'] or 'active'} wait={row['wait_seconds']}s "
                  f"runtime={row['runtime_seconds']}s owner={row['owner_liveness']}")
    return 0


def cmd_request(args) -> int:
    con = connect()
    result = pool.request_device(con, args.kind, args.name, args.profile, args.os, holder_name(),
                                 args.reason, args.image or "")
    emit(result)
    return {"exists": 0, "created": 0, "pending": 4, "failed": 1}.get(result["status"], 1)


def cmd_requests(args) -> int:
    con = connect()
    if args.action == "list":
        emit(pool.requests(con))
        return 0
    emit(pool.decide(con, args.id, args.action == "approve"))
    return 0


def cmd_db(args) -> int:
    con = connect()
    if args.action == "stats":
        emit(retention.stats(con))
    else:
        emit(retention.prune(con, dry_run=args.dry_run))
    return 0


def cmd_config(args) -> int:
    con = connect()
    if args.key is None:
        settings = dict(DEFAULTS)
        for key, value in con.execute("SELECT key, value FROM settings"):
            if key in settings:
                settings[key] = int(value)
        emit(settings)
        return 0
    if args.key not in DEFAULTS:
        print(f"devlease: unknown key; known: {', '.join(DEFAULTS)}", file=sys.stderr)
        return 2
    if args.value is not None:
        value = int(args.value)
        if args.key == "history_retention_days" and not 1 <= value <= 36500:
            raise pool.BadRequest("history_retention_days must be between 1 and 36500")
        with tx(con):
            con.execute("INSERT OR REPLACE INTO settings(key, value) VALUES(?,?)", (args.key, str(value)))
    emit({args.key: pool.cfg(con, args.key)})
    return 0


def cmd_serve(args) -> int:
    from .server import serve
    serve(args.port or pool.cfg(connect(), "port"))
    return 0


def cmd_service(args) -> int:
    from . import service
    port = args.port or pool.cfg(connect(), "port")
    if args.action == "install":
        print(service.install(port))
        print(f"devlease: http://127.0.0.1:{port}")
    else:
        service.uninstall()
    return 0


def cmd_hook(args) -> int:
    if args.event == "probe":
        print("devlease: GUARD_NOT_VERIFIED: probe reached the CLI; the hook did not intercept "
              "this command. Stop device work; ask for the hook to be connected to this runner, "
              "then retry devlease hook probe as a separate tool call.", file=sys.stderr)
        return 1
    from .hook import main as hook_main
    return hook_main()


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(prog="devlease", description="Lease iOS simulators and Android emulators.")
    sub = p.add_subparsers(dest="cmd", required=True)

    a = sub.add_parser("acquire", help="take a device; waits in a queue when all are busy")
    add_spec(a)
    a.add_argument("--boot", action="store_true", help="boot the device and wait until it is ready")
    a.add_argument("--pid", type=int, help="end the lease when this process dies")
    a.set_defaults(fn=cmd_acquire)

    r = sub.add_parser("run", help="hold a device for one command: devlease run --kind ios --ttl 20m -- cmd")
    add_spec(r)
    r.add_argument("--boot", action="store_true")
    r.add_argument("command", nargs=argparse.REMAINDER)
    r.set_defaults(fn=cmd_run)

    rel = sub.add_parser("release", help="give a device back")
    rel.add_argument("lease", type=int)
    rel.add_argument("--keep-booted", action="store_true")
    rel.set_defaults(fn=cmd_release)

    ren = sub.add_parser("renew", help="extend a lease (each time at most the machine cap)")
    ren.add_argument("lease", type=int)
    ren.add_argument("--ttl", required=True)
    ren.set_defaults(fn=cmd_renew)

    st = sub.add_parser("status", aliases=["list"], help="the registry and who holds what")
    st.add_argument("--json", action="store_true")
    st.set_defaults(fn=cmd_status)

    hist = sub.add_parser("history", help="stored lease history and events, without device inspection")
    hist.add_argument("--json", action="store_true")
    hist.add_argument("--limit", type=int, default=100, help="most recent leases, 1..1000 (default 100)")
    hist.set_defaults(fn=cmd_history)

    apps = sub.add_parser("apps", help="inspect or uninstall apps on an exact, running, free device")
    app_actions = apps.add_subparsers(dest="action", required=True)
    for action in ("list", "uninstall"):
        app = app_actions.add_parser(action)
        app.add_argument("--kind", required=True, choices=pool.KINDS)
        app.add_argument("--device", required=True, help="exact native ID: iOS UDID or Android AVD name")
        if action == "list":
            app.add_argument("--json", action="store_true", help="machine-readable device and apps")
        else:
            app.add_argument("app_id", help="exact bundle/package ID; uninstall deletes its data")
            app.add_argument("--yes", action="store_true", help="confirm uninstall and application data loss")
        app.set_defaults(fn=cmd_apps)

    q = sub.add_parser("request-device", help="ask for a device that is not in the pool")
    q.add_argument("--kind", required=True, choices=pool.KINDS)
    q.add_argument("--name", required=True, help="name of the new device")
    q.add_argument("--profile", required=True,
                   help="iOS: simulator device type such as 'iPhone 17 Pro'; Android: device definition such as pixel_8")
    q.add_argument("--os", required=True, help="iOS version such as 27.0, or Android API level such as 35")
    q.add_argument("--image", help="Android system image package, if not google_apis for this machine")
    q.add_argument("--reason", required=True)
    q.set_defaults(fn=cmd_request)

    rq = sub.add_parser("requests", help="list, approve or reject creation requests")
    rq.add_argument("action", choices=["list", "approve", "reject"])
    rq.add_argument("id", type=int, nargs="?")
    rq.set_defaults(fn=cmd_requests)

    database = sub.add_parser("db", help="inspect registry size and prune completed history")
    actions = database.add_subparsers(dest="action", required=True)
    actions.add_parser("stats", help="show registry counts and size")
    prune = actions.add_parser("prune", help="delete history older than history_retention_days")
    prune.add_argument("--dry-run", action="store_true", help="count eligible records without deleting them")
    database.set_defaults(fn=cmd_db)

    c = sub.add_parser("config", help="show or change machine-wide limits")
    c.add_argument("key", nargs="?")
    c.add_argument("value", nargs="?")
    c.set_defaults(fn=cmd_config)

    s = sub.add_parser("serve", help="run the web page")
    s.add_argument("--port", type=int)
    s.set_defaults(fn=cmd_serve)

    sv = sub.add_parser("service", help="install or remove the web page as a LaunchAgent")
    sv.add_argument("action", choices=["install", "uninstall"])
    sv.add_argument("--port", type=int)
    sv.set_defaults(fn=cmd_service)

    h = sub.add_parser("hook", help="agent hook entry point")
    h.add_argument("event", choices=["pretool", "probe"],
                   help="pretool: handle a Bash hook event; probe: check interception in this client")
    h.set_defaults(fn=cmd_hook)
    return p


def main(argv=None) -> int:
    args = build_parser().parse_args(argv)
    if args.cmd == "run" and args.command and args.command[0] == "--":
        args.command = args.command[1:]
    if args.cmd == "requests" and args.action != "list" and args.id is None:
        print("devlease: requests approve|reject needs an id", file=sys.stderr)
        return 2
    try:
        return args.fn(args)
    except pool.BadRequest as e:
        print(f"devlease: {e}", file=sys.stderr)
        return 2
    except pool.NoMatch as e:
        print(f"devlease: {e}. If you need it, ask: devlease request-device --kind {args.kind} ...", file=sys.stderr)
        return EXIT_NO_MATCH
    except pool.Timeout as e:
        print(f"devlease: {e}", file=sys.stderr)
        return EXIT_TIMEOUT
    except backends.BackendError as e:
        print(f"devlease: {e}", file=sys.stderr)
        return 1
    except (sqlite3.Error, OSError) as e:
        print(f"devlease: REGISTRY_UNAVAILABLE: {e}. Stop device work; "
              "restore registry access, then verify with devlease status --json.", file=sys.stderr)
        return 1
    except ValueError as e:
        print(f"devlease: invalid value: {e}", file=sys.stderr)
        return 2
    except KeyboardInterrupt:
        return 130
