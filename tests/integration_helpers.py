"""Isolated command fixtures shared by the mobile integration examples."""
import contextlib
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
DEVLEASE_BIN = Path(os.environ.get("DEVLEASE_BIN", ROOT / "devlease"))
DEVICES = {"devices": [
    {"kind": "ios", "native_id": "UDID-FLUTTER", "name": "Flutter iPhone",
     "profile": "phone", "os": "27.0"},
    {"kind": "android", "native_id": "Flutter_Pixel_API_35", "name": "Flutter Pixel",
     "profile": "phone", "os": "35"},
]}


class MobileFixture(unittest.TestCase):
    def setUp(self):
        self.assertTrue(DEVLEASE_BIN.is_absolute(), "DEVLEASE_BIN must be an absolute path")
        self.assertTrue(DEVLEASE_BIN.is_file() and os.access(DEVLEASE_BIN, os.X_OK),
                        f"build the Go binary at {DEVLEASE_BIN} or set DEVLEASE_BIN")
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.dir = Path(self.tmp.name)
        self.project = self.dir / "mobile project"
        self.project.mkdir()
        self.bin = self.dir / "bin"
        self.bin.mkdir()
        self.fake = self.dir / "devices.json"
        self.fake.write_text(json.dumps(DEVICES))
        home = self.dir / "home"
        home.mkdir()
        # No inherited tool configuration, leases, trust, or make flags.
        self.env = {
            "PATH": str(self.bin) + os.pathsep + os.defpath,
            "HOME": str(home),
            "DEVLEASE_BIN": str(DEVLEASE_BIN),
            "DEVLEASE_DIR": str(self.dir / "state"),
            "DEVLEASE_FAKE_FILE": str(self.fake),
            "DEVLEASE_HOLDER": "mobile example test",
            "ANDROID_HOME": str(self.dir / "sdk"),
            "ANDROID_SDK_ROOT": str(self.dir / "sdk"),
            "ANDROID_AVD_HOME": str(self.dir / "avds"),
            "HELP_TRACE": str(self.dir / "help.jsonl"),
            "EXAMPLE_TRACE": str(self.dir / "commands.jsonl"),
            "CLIENT_TRACE": str(self.dir / "client.jsonl"),
            "MISE_CONFIG_DIR": str(self.dir / "mise-config"),
            "MISE_DATA_DIR": str(self.dir / "mise-data"),
            "MISE_CACHE_DIR": str(self.dir / "mise-cache"),
            "MISE_STATE_DIR": str(self.dir / "mise-state"),
            "XDG_CONFIG_HOME": str(self.dir / "config"),
            "XDG_DATA_HOME": str(self.dir / "data"),
            "XDG_CACHE_HOME": str(self.dir / "cache"),
            "XDG_STATE_HOME": str(self.dir / "state-xdg"),
        }
        if directory := os.getenv("GOCOVERDIR"):
            self.env["GOCOVERDIR"] = directory
        self.executable("devlease", '''
import json, os, sys
with open(os.environ["EXAMPLE_TRACE"], "a") as trace:
    trace.write(json.dumps({"args": sys.argv[1:], "lease": os.getenv("DEVLEASE_LEASE")}) + "\\n")
os.execv(os.environ["DEVLEASE_BIN"], [os.environ["DEVLEASE_BIN"], *sys.argv[1:]])
''')
        self.executable(self.client_name, '''
import json, os, subprocess, sys
if "--help" in sys.argv:
    with open(os.environ["HELP_TRACE"], "a") as trace:
        trace.write(json.dumps(sys.argv[1:]) + "\\n")
    flag = os.getenv("ANDROID_FLAG", "--device") if sys.argv[1] == "run-android" else os.getenv("IOS_FLAG", "--udid")
    print("Usage: " + sys.argv[1] + " [options]\\n  " + flag + " <string>  exact target")
    raise SystemExit(int(os.getenv("HELP_EXIT", "0")))
state = subprocess.run([os.environ["DEVLEASE_BIN"], "status", "--json"],
                       capture_output=True, text=True, check=True)
with open(os.environ["CLIENT_TRACE"], "a") as trace:
    trace.write(json.dumps({"args": sys.argv[1:],
                           "device": os.getenv("DEVLEASE_DEVICE"),
                           "serial": os.getenv("DEVLEASE_SERIAL"),
                           "lease": os.getenv("DEVLEASE_LEASE"),
                           "state": json.loads(state.stdout)}) + "\\n")
raise SystemExit(int(os.getenv("CLIENT_EXIT", "0")))
''')

    def executable(self, name, source):
        path = self.bin / name
        path.write_text(f"#!{sys.executable}\n" + source)
        path.chmod(0o755)

    @contextlib.contextmanager
    def fake_options(self, options):
        if options is None:
            yield
            return
        original = self.fake.read_text()
        data = json.loads(original)
        data.update(options)
        self.fake.write_text(json.dumps(data))
        try:
            yield
        finally:
            self.fake.write_text(original)

    def run_command(self, command, *, fake=None, **env):
        with self.fake_options(fake):
            return subprocess.run(command, cwd=self.project, env={**self.env, **env},
                                  capture_output=True, text=True, timeout=20)

    def records(self, name):
        path = Path(self.env[name])
        return [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []

    def install_example(self, filename):
        source = self.examples / filename
        self.assertTrue(source.is_file(), f"missing standalone mobile example: {source}")
        shutil.copyfile(source, self.project / filename)

    def runner(self, name):
        path = shutil.which(name)
        if not path:
            self.skipTest(f"{name} is required to execute this example")
        return path

    def assert_run(self, command, kind, expected_code=0, expected_args=None,
                   shutdown_failure=False, **env):
        previous_calls = len(self.records("EXAMPLE_TRACE"))
        previous_client = len(self.records("CLIENT_TRACE"))
        fake = ({"operations": {"shutdown": {"error": "fixture shutdown failed"}}}
                if shutdown_failure else None)
        result = self.run_command(command, fake=fake, **env)
        self.assertEqual(result.returncode, expected_code, result.stdout + result.stderr)
        calls = self.records("EXAMPLE_TRACE")[previous_calls:]
        self.assertEqual(len(calls), 1, calls)
        self.assertIsNone(calls[0]["lease"], "the example must own the only devlease wrapper")
        self.assertEqual(calls[0]["args"][:3], ["run", "--kind", kind])
        self.assertIn("--boot", calls[0]["args"])
        client = self.records("CLIENT_TRACE")[previous_client:]
        self.assertEqual(len(client), 1, client)
        record = client[0]
        device = "UDID-FLUTTER" if kind == "ios" else "Flutter_Pixel_API_35"
        serial = "UDID-FLUTTER" if kind == "ios" else "emulator-5554"
        self.assertEqual(record["device"], device)
        self.assertEqual(record["serial"], serial)
        self.assertEqual(record["args"], expected_args or ["run", "-d", serial])
        active = [d for d in record["state"]["devices"] if d["lease"]]
        self.assertEqual(len(active), 1, active)
        self.assertEqual(active[0]["native_id"], device)
        self.assertEqual(str(active[0]["lease"]["id"]), record["lease"])
        self.assert_released(record["lease"])
        if shutdown_failure:
            self.assertIn("CLEANUP_PENDING", result.stderr)
            with contextlib.closing(sqlite3.connect(Path(self.env["DEVLEASE_DIR"]) / "devlease.db")) as con:
                pending = con.execute("SELECT cleanup_pending FROM leases WHERE id=?",
                                      (record["lease"],)).fetchone()
            self.assertEqual(pending, (1,))
            retry = self.run_command([str(DEVLEASE_BIN), "release", record["lease"]])
            self.assertEqual(retry.returncode, 0, retry.stderr)
        status = self.run_command([str(DEVLEASE_BIN), "status", "--json"])
        self.assertEqual(status.returncode, 0, status.stderr)
        state = json.loads(status.stdout)
        self.assertTrue(all(d["lease"] is None for d in state["devices"]))
        self.assertEqual(state["waiters"], [])
        history = next(row for row in state["history"] if str(row["id"]) == record["lease"])
        self.assertEqual(history["end_reason"], "released")
        log = self.fake.with_suffix(".log").read_text().splitlines()
        self.assertEqual(log[-2:], [f"boot {device}", f"shutdown {device}"])
        return result

    def assert_released(self, lease_id):
        # status reaps a dead run owner, so inspect storage before invoking it.
        with contextlib.closing(sqlite3.connect(Path(self.env["DEVLEASE_DIR"]) / "devlease.db")) as con:
            row = con.execute("SELECT released_at, end_reason FROM leases WHERE id=?", (lease_id,)).fetchone()
        self.assertIsNotNone(row, lease_id)
        self.assertIsNotNone(row[0], row)
        self.assertEqual(row[1], "released")

    def command(self, tool, kind):
        runner = self.runner(tool)
        self.install_example("Makefile" if tool == "make" else "mise.toml")
        return ([runner, f"{self.target}-{kind}"] if tool == "make" else
                [runner, "run", "--skip-tools", f"{self.target}-{kind}"])
