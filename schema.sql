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
  hook_owner TEXT,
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
