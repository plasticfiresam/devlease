"""Runtime observations and free-device controls shared by CLI and dashboard.

Observations are cached facts, not reservations. Every operation takes the same
locks as acquisition/cleanup, then checks current reservations in a transaction.
Platform commands run outside SQLite and inherit all protected device locks.
"""
import contextlib
import json
import time

from . import backends, pool
from .db import tx

MAX_AGE = 90


def observe(backend, inventory, running=None):
    if running is None:
        running = backend.running_devices(inventory)
    observed = getattr(backend, "observation", None)
    if observed is not None:
        return observed
    ports = dict(running)
    return {d["native_id"]: {"state": "running" if d["native_id"] in ports else
                              d.get("runtime_state", "off"), "port": ports.get(d["native_id"]),
                              "error": None} for d in inventory}


def record(con, kind, observations=None, error=None, *, checked_at=None):
    """Order scans by start time; a slow scan must not undo a later power action."""
    if checked_at is None:
        checked_at = time.time()
    with tx(con):
        previous = cached(con, kind)
        if previous["checked_at"] is not None and previous["checked_at"] > checked_at:
            return
        devices = observations or {}
        for name, item in previous["devices"].items():
            if item.get("checked_at", 0) > checked_at:
                devices[name] = item
        data = {"checked_at": checked_at, "devices": devices, "error": error}
        con.execute("INSERT OR REPLACE INTO settings(key,value) VALUES(?,?)",
                    (f"runtime_{kind}", json.dumps(data)))


def cached(con, kind):
    row = con.execute("SELECT value FROM settings WHERE key=?", (f"runtime_{kind}",)).fetchone()
    return json.loads(row[0]) if row else {"devices": {}, "checked_at": None, "error": "Not observed yet"}


def view(cache, native_id, now):
    item = cache["devices"].get(native_id, {})
    checked = item.get("checked_at", cache["checked_at"])
    stale = checked is None or now - checked > MAX_AGE
    state = "unknown" if stale else item.get("state", "unknown")
    return {"state": state, "checked_at": checked, "port": item.get("port") if state == "running" else None,
            "error": "Runtime observation is stale" if stale and checked else
                     item.get("error") if item else cache.get("error")}


def update_runtime(con, device, current, *, manual_start=False):
    with tx(con):
        cache = cached(con, device["kind"])
        cache["devices"][device["native_id"]] = dict(current, checked_at=time.time())
        con.execute("INSERT OR REPLACE INTO settings(key,value) VALUES(?,?)",
                    (f"runtime_{device['kind']}", json.dumps(cache)))
        if manual_start:
            con.execute("INSERT OR REPLACE INTO settings(key,value) VALUES(?,?)",
                        (f"manual_boot_{device['id']}", str(time.time_ns())))


def manual_boots(con):
    return {int(row["key"].removeprefix("manual_boot_")): row["value"] for row in con.execute(
        "SELECT key,value FROM settings WHERE key GLOB 'manual_boot_[0-9]*'")}


def refresh(con, kind):
    """Publish discovery independently of any subsequent idle-policy checks."""
    backend = backends.get(kind)
    checked_at = time.time()
    try:
        inventory = backend.list_devices()
        due = pool.register_devices(con, backend, inventory)
        running = backend.running_devices(inventory)
        observations = observe(backend, inventory, running)
    except (RuntimeError, OSError, ValueError) as e:
        record(con, kind, error=str(e), checked_at=checked_at)
        raise
    record(con, kind, observations, checked_at=checked_at)
    return backend, due, running


def exact_device(con, kind, native_id):
    if kind not in pool.KINDS or not isinstance(native_id, str) or not native_id:
        raise pool.BadRequest("kind and exact native ID are required")
    pool.sync(con, kind)
    row = con.execute("SELECT * FROM devices WHERE kind=? AND native_id=? AND present=1",
                      (kind, native_id)).fetchone()
    if row is None:
        raise pool.BadRequest("no device with that exact native ID")
    return row["id"]


def _device(con, device_id):
    row = con.execute("SELECT * FROM devices WHERE id=? AND present=1", (device_id,)).fetchone()
    if row is None:
        raise pool.BadRequest("device is no longer installed")
    return dict(row)


@contextlib.contextmanager
def _reserved(con, device_id, port):
    with contextlib.ExitStack() as locks:
        with tx(con):
            device = _device(con, device_id)
            ids = {device_id}
            if device["kind"] == "android":
                ids.update(r[0] for r in con.execute(
                    "SELECT id FROM devices WHERE kind='android' AND port IN (?,?)",
                    (port, device["port"])))
            fds = tuple(locks.enter_context(pool.device_lock(i)) for i in sorted(ids))
            if None in fds:
                raise pool.BadRequest("device is busy with another operation")
            for i in ids:
                if con.execute("SELECT 1 FROM leases WHERE device_id=? AND "
                               "(released_at IS NULL OR cleanup_pending=1)", (i,)).fetchone():
                    raise pool.BadRequest("device or Android port is leased or reserved for cleanup")
                if backends.owned_busy(i):
                    raise pool.BadRequest("device has an unfinished owned process")
        yield device, fds


def operate(con, device_id, action, *, app_id=None, confirm=False, generation=None):
    """Operate only on a free device. Browser labels/lease IDs never prove ownership."""
    if action not in ("start", "shutdown", "apps", "uninstall"):
        raise pool.BadRequest("unknown device action")
    if action == "uninstall":
        if confirm is not True:
            raise pool.BadRequest("uninstall deletes application data; explicit confirmation is required")
        backends.validate_app_id(app_id)
    initial = _device(con, device_id)
    # Reject known reservations before paying for discovery. The locked check below
    # is authoritative, including a lease that commits during the observation.
    if con.execute("SELECT 1 FROM leases WHERE device_id=? AND "
                   "(released_at IS NULL OR cleanup_pending=1)", (device_id,)).fetchone():
        raise pool.BadRequest("device is leased or reserved for cleanup")
    backend = backends.get(initial["kind"])
    checked_at = time.time()
    try:
        inventory = backend.list_devices()
        observation = observe(backend, inventory).get(initial["native_id"], {"state": "unknown"})
    except (RuntimeError, OSError, ValueError) as e:
        record(con, initial["kind"], error=str(e), checked_at=checked_at)
        raise
    port = observation.get("port") if observation["state"] == "running" else initial["port"]
    with _reserved(con, device_id, port) as (device, fds):
        if (device["kind"], device["native_id"], device["port"]) != (
                initial["kind"], initial["native_id"], initial["port"]):
            raise pool.BadRequest("device assignment changed; retry the operation")
        try:
            current = observe(backend, backend.list_devices()).get(device["native_id"], {"state": "unknown"})
        except (RuntimeError, OSError, ValueError) as e:
            update_runtime(con, device, {"state": "unknown", "port": None, "error": str(e)})
            raise
        if (current["state"], current.get("port")) != (observation["state"], observation.get("port")):
            update_runtime(con, device, current)
            raise pool.BadRequest("device runtime changed; retry the operation")
        if current["state"] == "unknown":
            update_runtime(con, device, current)
            raise pool.BadRequest("device runtime is unknown; rescan before operating")
        target = dict(device, port=port)
        if action in ("apps", "uninstall"):
            # Application-level refusals are not evidence of a power transition.
            update_runtime(con, device, current)
            if current["state"] != "running":
                raise pool.BadRequest("apps require a running device")
            # A lease can start and end while a browser confirmation is open.
            # Read its marker under the same reservation that protects the app command.
            last = con.execute("SELECT value FROM settings WHERE key=?", (f"last_lease_{device_id}",)).fetchone()
            current_generation = int(last[0]) if last else 0
            if generation is not None and generation != current_generation:
                raise pool.BadRequest("Device was leased since this list was loaded. Refresh apps and confirm again.")
            if action == "apps":
                apps = backend.list_apps(target, lock_fds=fds, timeout=20)
                for app in apps:
                    app["removable"] = app["type"] == "user" and backends.valid_app_id(app["id"])
                return {"device": device_id, "native_id": device["native_id"], "kind": device["kind"],
                        "serial": backend.serial(target), "generation": current_generation, "apps": apps}
            backend.uninstall_app(target, app_id, lock_fds=fds, timeout=30)
            return {"status": "ok", "device": device_id, "native_id": device["native_id"],
                    "runtime": current, "app_id": app_id}
        try:
            if action == "start":
                if current["state"] != "running":
                    if device["kind"] == "android":
                        backend.verify_assignment(target)
                    backend.boot(target, lock_fd=fds[0], timeout=120)
                current = {"state": "running", "port": target["port"], "error": None}
            elif action == "shutdown":
                if current["state"] == "running":
                    backend.shutdown(target, lock_fds=fds, timeout=30)
                current = {"state": "off", "port": None, "error": None}
        except (RuntimeError, OSError, ValueError) as e:
            update_runtime(con, device, {"state": "unknown", "port": None, "error": str(e)})
            raise
        update_runtime(con, device, current, manual_start=action == "start")
        return {"status": "ok", "device": device_id, "native_id": device["native_id"],
                "runtime": current, "app_id": app_id}
