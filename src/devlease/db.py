"""SQLite storage shared by every agent and the web service on one machine."""
import contextlib
import os
import sqlite3
from pathlib import Path

SCHEMA_VERSION = 2

SCHEMA = """
CREATE TABLE IF NOT EXISTS devices(
  id INTEGER PRIMARY KEY,
  kind TEXT NOT NULL,
  native_id TEXT NOT NULL,
  name TEXT NOT NULL,
  profile TEXT NOT NULL,
  os TEXT NOT NULL DEFAULT '',
  port INTEGER,
  present INTEGER NOT NULL DEFAULT 1,
  UNIQUE(kind, native_id)
);
CREATE TABLE IF NOT EXISTS leases(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  device_id INTEGER NOT NULL REFERENCES devices(id),
  lease_port INTEGER,
  holder TEXT NOT NULL,
  pid INTEGER,
  note TEXT NOT NULL DEFAULT '',
  acquired_at REAL NOT NULL,
  expires_at REAL NOT NULL,
  released_at REAL,
  end_reason TEXT,
  pid_start TEXT,
  run_owner INTEGER NOT NULL DEFAULT 0,
  cleanup_pending INTEGER NOT NULL DEFAULT 0,
  cleanup_shutdown INTEGER NOT NULL DEFAULT 1,
  cleanup_error TEXT,
  wait_seconds REAL,
  context TEXT,
  cleanup_failures INTEGER NOT NULL DEFAULT 0,
  cleanup_retry_at REAL NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS leases_active ON leases(device_id) WHERE released_at IS NULL;
CREATE INDEX IF NOT EXISTS leases_busy ON leases(device_id) WHERE released_at IS NULL OR cleanup_pending=1;
CREATE INDEX IF NOT EXISTS leases_released ON leases(released_at) WHERE cleanup_pending=0;
CREATE TABLE IF NOT EXISTS lease_events(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  lease_id INTEGER NOT NULL REFERENCES leases(id),
  at REAL NOT NULL,
  event TEXT NOT NULL,
  shutdown INTEGER,
  run_id INTEGER,
  source TEXT
);
CREATE INDEX IF NOT EXISTS lease_events_lease ON lease_events(lease_id, id);
CREATE TABLE IF NOT EXISTS lease_runs(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  lease_id INTEGER NOT NULL REFERENCES leases(id),
  borrowed INTEGER NOT NULL,
  context TEXT NOT NULL,
  created_at REAL NOT NULL,
  started_at REAL,
  finished_at REAL,
  runtime_seconds REAL,
  reason TEXT,
  exit_code INTEGER,
  signal INTEGER
);
CREATE INDEX IF NOT EXISTS lease_runs_lease ON lease_runs(lease_id, id);
CREATE TABLE IF NOT EXISTS waiters(
  id INTEGER PRIMARY KEY,
  kind TEXT NOT NULL,
  profile TEXT,
  os TEXT,
  device TEXT,
  holder TEXT NOT NULL,
  pid INTEGER NOT NULL,
  note TEXT NOT NULL DEFAULT '',
  since REAL NOT NULL
);
CREATE TABLE IF NOT EXISTS requests(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  kind TEXT NOT NULL,
  name TEXT NOT NULL,
  profile TEXT NOT NULL,
  os TEXT NOT NULL,
  image TEXT NOT NULL DEFAULT '',
  holder TEXT NOT NULL,
  reason TEXT NOT NULL,
  status TEXT NOT NULL,
  result TEXT NOT NULL DEFAULT '',
  created_native_id TEXT,
  created_at REAL NOT NULL,
  decided_at REAL
);
CREATE TABLE IF NOT EXISTS settings(key TEXT PRIMARY KEY, value TEXT NOT NULL);
"""

# Limits are one set of numbers for the whole machine, changed with `devlease config`.
DEFAULTS = {
    "max_ttl": 1800,          # seconds: the longest lease or renewal
    "limit_ios": 2,           # simulators leased at once
    "limit_android": 2,       # emulators leased at once
    "max_devices_ios": 8,     # pool size above which a creation request needs a human
    "max_devices_android": 4,
    "min_free_gb": 20,        # free disk below which a creation request needs a human
    "history_retention_days": 14,
    "port": 7788,
}


def state_dir() -> Path:
    path = Path(os.environ.get("DEVLEASE_DIR") or Path.home() / ".cache" / "devlease")
    path.mkdir(parents=True, exist_ok=True)
    return path


def connect(timeout=1.0) -> sqlite3.Connection:
    con = sqlite3.connect(state_dir() / "devlease.db", timeout=timeout, isolation_level=None)
    con.row_factory = sqlite3.Row
    if con.execute("PRAGMA user_version").fetchone()[0] < SCHEMA_VERSION:
        _migrate(con)
    return con


def _migrate(con):
    con.execute("PRAGMA journal_mode=WAL")
    foreign_keys = con.execute("PRAGMA foreign_keys").fetchone()[0]
    con.execute("PRAGMA foreign_keys=OFF")
    try:
        with tx(con):
            # Another process may have upgraded the registry while we waited for the lock.
            if con.execute("PRAGMA user_version").fetchone()[0] >= SCHEMA_VERSION:
                return
            # Rebuild only prunable tables: SQLite cannot add AUTOINCREMENT with ALTER.
            # Copy by column name so pre-history leases retain unknown facts as NULL.
            for statement in SCHEMA.split(";"):
                if not statement.strip():
                    continue
                if "AUTOINCREMENT" in statement:
                    table = statement.split("(", 1)[0].split()[-1]
                    old = {r["name"] for r in con.execute(f"PRAGMA table_info({table})")}
                    if old:
                        con.execute(statement.replace(f"{table}(", f"new_{table}(", 1))
                        fields = ",".join(r["name"] for r in con.execute(f"PRAGMA table_info(new_{table})")
                                          if r["name"] in old)
                        con.execute(f"INSERT INTO new_{table}({fields}) SELECT {fields} FROM {table}")
                        con.execute(f"DROP TABLE {table}")
                        con.execute(f"ALTER TABLE new_{table} RENAME TO {table}")
                        continue
                con.execute(statement)
            con.execute("UPDATE leases SET lease_port=(SELECT port FROM devices WHERE id=leases.device_id) "
                        "WHERE lease_port IS NULL AND device_id IN (SELECT id FROM devices WHERE kind='android')")
            if con.execute("PRAGMA foreign_key_check").fetchone():
                raise sqlite3.IntegrityError("inconsistent lease history")
            con.execute(f"PRAGMA user_version={SCHEMA_VERSION}")
    finally:
        con.execute(f"PRAGMA foreign_keys={foreign_keys}")


@contextlib.contextmanager
def snapshot(con: sqlite3.Connection):
    """Keep related reads on one WAL snapshot without reserving the writer lock."""
    con.execute("BEGIN")
    try:
        yield con
    finally:
        con.execute("ROLLBACK")


@contextlib.contextmanager
def tx(con: sqlite3.Connection):
    """A write transaction that takes the lock up front, so two agents never interleave."""
    con.execute("BEGIN IMMEDIATE")
    try:
        yield con
    except BaseException:
        con.execute("ROLLBACK")
        raise
    else:
        con.execute("COMMIT")


def cfg(con: sqlite3.Connection, key: str) -> int:
    row = con.execute("SELECT value FROM settings WHERE key=?", (key,)).fetchone()
    return int(row["value"]) if row else DEFAULTS[key]
