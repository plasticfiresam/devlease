"""Bound registry history without touching active work or reusing its identifiers."""
import fcntl
import time

from .db import cfg, snapshot, state_dir, tx

DAY = 86400
BATCH = 100
ELIGIBLE = {
    "leases": """released_at <= :cutoff AND cleanup_pending=0
        AND NOT EXISTS (SELECT 1 FROM lease_runs WHERE lease_id=leases.id
                        AND (finished_at IS NULL OR finished_at > :cutoff))
        AND NOT EXISTS (SELECT 1 FROM lease_events WHERE lease_id=leases.id AND at > :cutoff)""",
    "requests": "status IN ('created','failed','rejected') AND decided_at <= :cutoff",
}


def stats(con):
    with snapshot(con):
        counts = {table: con.execute(f"SELECT count(*) FROM {table}").fetchone()[0]
                  for table in ("devices", "leases", "lease_runs", "lease_events", "requests", "waiters")}
        counts["history_retention_days"] = cfg(con, "history_retention_days")
        counts["size_bytes"] = (con.execute("PRAGMA page_count").fetchone()[0]
                                * con.execute("PRAGMA page_size").fetchone()[0])
        return counts


def _batch(con, table, cutoff, after, counts, dry_run):
    ids = [row[0] for row in con.execute(
        f"SELECT id FROM {table} WHERE id > :after AND {ELIGIBLE[table]} ORDER BY id LIMIT :size",
        {"after": after, "cutoff": cutoff, "size": BATCH})]
    if not ids:
        return None
    slots = ','.join('?' for _ in ids)
    if table == "leases":
        for child in ("lease_events", "lease_runs"):
            where = f"FROM {child} WHERE lease_id IN ({slots})"
            if dry_run:
                counts[child] += con.execute(f"SELECT count(*) {where}", ids).fetchone()[0]
            else:
                counts[child] += con.execute(f"DELETE {where}", ids).rowcount
    if not dry_run:
        con.execute(f"DELETE FROM {table} WHERE id IN ({slots})", ids)
    counts[table] += len(ids)
    return ids[-1] if len(ids) == BATCH else None


def prune(con, *, dry_run=False):
    counts = dict.fromkeys(("leases", "lease_events", "lease_runs", "requests"), 0)
    now = time.time()
    if dry_run:
        with snapshot(con):
            cutoff = now - cfg(con, "history_retention_days") * DAY
            for table in ELIGIBLE:
                after = 0
                while after is not None:
                    after = _batch(con, table, cutoff, after, counts, True)
    else:
        for table in ELIGIBLE:
            after = 0
            while after is not None:
                # Select and delete under one writer lock, released between batches.
                with tx(con):
                    cutoff = now - cfg(con, "history_retention_days") * DAY
                    after = _batch(con, table, cutoff, after, counts, False)
    return counts


def prune_if_due(con):
    now = time.time()
    def due():
        row = con.execute("SELECT value FROM settings WHERE key='last_prune'").fetchone()
        return not row or now - float(row[0]) >= DAY

    if not due():
        return
    # Serialize whole passes without holding the SQLite writer between batches.
    # A crash releases the lock and leaves the next pass eligible for an immediate retry.
    with (state_dir() / "prune.lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return
        if not due():
            return
        prune(con)
        with tx(con):
            con.execute("INSERT OR REPLACE INTO settings(key,value) VALUES('last_prune',?)", (str(now),))
