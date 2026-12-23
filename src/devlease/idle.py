"""Shut down continuously observed, booted pool devices without a lease.

Only the service performs this work. A manual launch and a device left running
by ``release --keep-booted`` follow the same rule: input events and application
activity are not leases. Timers live in memory so downtime before service
startup cannot count as observed idle time.
"""
import sys
import time
from contextlib import ExitStack

from . import backends, controls, pool, service_config
from .db import snapshot, tx


def _busy(con):
    """Return device IDs that an active lease or unfinished cleanup still reserves."""
    return {row[0] for row in con.execute(
        "SELECT device_id FROM leases WHERE released_at IS NULL OR cleanup_pending=1")}


def _leased_since(con, last_lease):
    """Find devices leased after a previous snapshot, even if already released.

    Lease IDs increase across acquisitions. Comparing IDs rather than current
    holders catches short leases that fit entirely between discovery passes.
    """
    return {row[0] for row in con.execute("SELECT device_id FROM leases WHERE id>?", (last_lease,))}


class Monitor:
    """Track one platform's idle periods across successive service scans.

    ``since`` maps a registry device ID and observed console port (None on
    iOS) to the monotonic start of its current idle period. ``last_lease`` is
    the highest lease ID seen alongside the previous set of reservations.
    A monitor belongs to one discovery worker and is not shared across threads.
    """

    def __init__(self):
        self.since = {}
        self.last_lease = None
        self.manual_boots = {}

    def scan(self, con, kind):
        """Register the current inventory, check idle devices and return the next scan time.

        The return value is a wall-clock deadline for the service scheduler.
        Only devices observed running and free in consecutive passes keep their
        timers. A changed port, intervening lease, absence or disabled policy
        starts a new observation period. Shutdown requires strictly more than
        the configured interval, not merely reaching the threshold.

        A backend shutdown failure is logged and retried on a later pass if
        still eligible. Discovery, configuration and registry errors propagate
        to the worker, which discards this monitor rather than trust stale data.
        """
        backend, due, running = controls.refresh(con, kind)
        previous, self.since = self.since, {}
        timeout = service_config.idle_shutdown_seconds()
        if not timeout:
            return due
        if not running:
            self.last_lease = None
            return due
        with snapshot(con):
            devices = {d["native_id"]: d for d in con.execute(
                "SELECT id, native_id, port FROM devices WHERE kind=? AND present=1", (kind,))}
            busy = _busy(con)
            changed = _leased_since(con, self.last_lease) if previous else set()
            manual_boots = controls.manual_boots(con)
            changed.update(i for i, stamp in manual_boots.items() if self.manual_boots.get(i) != stamp)
            self.manual_boots = manual_boots
            self.last_lease = con.execute("SELECT COALESCE(MAX(id), 0) FROM leases").fetchone()[0]
        now = time.monotonic()
        for name, port in running:
            if name not in devices:
                continue
            device = devices[name]
            if device["id"] in busy:
                continue
            key = device["id"], port
            since = now if device["id"] in changed else previous.get(key, now)
            if now - since > timeout:
                try:
                    if self._shutdown(con, backend, device, port):
                        continue
                except (backends.BackendError, OSError) as e:
                    print(f"devlease: idle shutdown failed for {name}: {e}", file=sys.stderr)
            self.since[key] = since
        return due

    def _shutdown(self, con, backend, device, port) -> bool:
        """Revalidate ownership immediately before stopping the observed instance.

        An acquire may drop its device lock just before COMMIT. Take the SQLite
        writer lock to see that commit, then check for new leases, outstanding
        cleanup and owned processes. A manually started AVD may use a different
        device's assigned port, so reserve both IDs when necessary. Skip the
        attempt if either device is busy or its lock cannot be taken immediately.

        Release the writer lock before calling the backend. Keep the device
        locks through shutdown and pass all of them to backend children so
        a delayed command cannot race reassignment after a service crash.
        Return True only after shutdown. On a skipped attempt, keep the timer
        until the next scan can distinguish lock contention from a new lease.
        """
        with ExitStack() as locks:
            with tx(con):
                ids = {r[0] for r in con.execute(
                    "SELECT id FROM devices WHERE (id=? AND present=1) OR (kind='android' AND port=? AND id!=?)",
                    (device["id"], port, device["id"]))}
                starts = controls.manual_boots(con)
                if (device["id"] not in ids or ids & (_busy(con) | _leased_since(con, self.last_lease))
                        or starts.get(device["id"]) != self.manual_boots.get(device["id"])):
                    return False
                fds = tuple(locks.enter_context(pool.device_lock(i)) for i in ids)
                if None in fds or any(backends.owned_busy(i) for i in ids):
                    return False
            backend.shutdown({"native_id": device["native_id"], "port": port}, lock_fds=fds)
            controls.update_runtime(con, dict(device, kind=backend.kind),
                                    {"state": "off", "port": None, "error": None})
            print(f"devlease: shut down idle {backend.kind} device {device['native_id']}", flush=True)
            return True
