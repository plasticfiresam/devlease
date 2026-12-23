"""Exercise CLI clients sharing a registry, including writes without a Go notifier."""
import contextlib
import fcntl
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import tempfile
import time
import unittest

ROOT = Path(__file__).resolve().parents[1]
BIN = os.environ.get('DEVLEASE_BIN', str(ROOT / 'devlease'))


class Compatibility(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        folder = Path(tmp.name)
        devices = folder / 'devices.json'
        devices.write_text(json.dumps({'devices': [dict(kind='ios', native_id='A', name='Phone',
                                                        profile='phone', os='27.0')]}))
        self.env = dict(HOME=tmp.name, PATH=os.defpath, DEVLEASE_DIR=tmp.name,
                        DEVLEASE_FAKE_FILE=str(devices), DEVLEASE_HOLDER='fixture')
        if directory := os.getenv('GOCOVERDIR'):
            self.env['GOCOVERDIR'] = directory
        self.db = folder / 'devlease.db'

    def cli(self, *args):
        return json.loads(subprocess.check_output([BIN, *args], env=self.env, timeout=5))

    def test_irrelevant_hook_never_creates_a_registry(self):
        for command in ('git status', 'ls -la', 'go build ./...'):
            event = json.dumps({'tool_name': 'Bash', 'tool_input': {'command': command}})
            result = subprocess.run([BIN, 'hook', 'pretool'], env=self.env, capture_output=True,
                                    input=event, text=True, timeout=2)
            self.assertEqual((result.returncode, result.stderr), (0, ''))
            self.assertFalse(self.db.exists(), command)

    def test_waiter_wakes_when_another_client_ends_a_lease(self):
        first = self.cli('acquire', '--kind', 'ios', '--ttl', '5m')
        with subprocess.Popen([BIN, 'acquire', '--kind', 'ios', '--ttl', '1m', '--wait', '4s'],
                              env=self.env, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                              text=True) as waiter:
            self.assertIn('waiting', waiter.stderr.readline())
            # Older clients never send a Go-specific notification.
            with contextlib.closing(sqlite3.connect(self.db)) as con, con:
                con.execute('BEGIN IMMEDIATE')
                con.execute("UPDATE leases SET released_at=unixepoch(),end_reason='released' WHERE id=?",
                            (first['lease'],))
            output, error = waiter.communicate(timeout=2)
            self.assertEqual(waiter.returncode, 0, error)
            self.assertEqual(json.loads(output)['id'], 'A')

    def test_short_wait_recovers_when_sdk_drops_its_lock_without_a_wal_write(self):
        lease = self.cli("acquire", "--kind", "ios", "--ttl", "5m")
        with contextlib.closing(sqlite3.connect(self.db)) as con, con:
            con.execute("UPDATE leases SET released_at=unixepoch(),cleanup_pending=1 WHERE id=?",
                        (lease["lease"],))
        lock = self.db.parent / "device-1.lock"
        with lock.open("a") as sdk:
            fcntl.flock(sdk, fcntl.LOCK_EX)
            with subprocess.Popen([BIN, "acquire", "--kind", "ios", "--ttl", "5m", "--wait", ".2s"],
                                  env=self.env, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                  text=True) as waiter:
                self.assertIn("waiting", waiter.stderr.readline())
                # Keep the lock across the immediate post-subscription retry.
                time.sleep(.05)
                fcntl.flock(sdk, fcntl.LOCK_UN)
                output, error = waiter.communicate(timeout=3)
                self.assertEqual(waiter.returncode, 0, error)
                self.assertNotEqual(json.loads(output)["lease"], lease["lease"])

    def test_corrupt_settings_cannot_authorize_creation_or_history_deletion(self):
        self.cli("config")
        with contextlib.closing(sqlite3.connect(self.db)) as con, con:
            con.execute("INSERT INTO requests(kind,name,profile,os,holder,reason,status,created_at,decided_at) "
                        "VALUES('ios','old','phone','27','fixture','test','rejected',1,2)")
            con.execute("INSERT OR REPLACE INTO settings VALUES ('history_retention_days','invalid')")
        result = subprocess.run([BIN, "db", "prune"], env=self.env, capture_output=True, timeout=3)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(b"history_retention_days", result.stderr)
        with contextlib.closing(sqlite3.connect(self.db)) as con, con:
            self.assertEqual(con.execute("SELECT name FROM requests").fetchall(), [("old",)])
            con.execute("DELETE FROM settings WHERE key='history_retention_days'")
            con.execute("INSERT OR REPLACE INTO settings VALUES ('max_devices_ios','invalid')")
        result = subprocess.run([BIN, "request-device", "--kind", "ios", "--name", "New",
                                 "--profile", "New", "--os", "29", "--reason", "test"],
                                env=self.env, capture_output=True, timeout=3)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(b"max_devices_ios", result.stderr)
        self.assertFalse(Path(self.env["DEVLEASE_FAKE_FILE"]).with_suffix(".log").exists())

    def test_registration_matches_native_id_not_duplicate_name(self):
        self.cli('status', '--json')
        with contextlib.closing(sqlite3.connect(self.db)) as con, con:
            con.execute('BEGIN IMMEDIATE')
            con.execute("INSERT INTO requests(kind,name,profile,os,holder,reason,status,created_native_id,created_at) "
                        "VALUES('ios','Phone','phone','27','fixture','test','approved','B',1)")
        self.assertEqual(self.cli('requests', 'approve', '1')['status'], 'approved')
        file = Path(self.env['DEVLEASE_FAKE_FILE'])
        data = json.loads(file.read_text())
        data['devices'].append(dict(data['devices'][0], native_id='B'))
        file.write_text(json.dumps(data))
        result = self.cli('requests', 'approve', '1')
        self.assertEqual((result['status'], result['id']), ('created', 'B'))
