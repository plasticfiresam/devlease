#!/usr/bin/env python3
"""Compare a supplied Python checkout with the built Go CLI, entirely in temporary state.

Run from the project root: python3.13 scripts/parity.py --baseline /path/to/checkout
No source files are copied, and neither git nor any real device backend is invoked.
"""

import argparse
import contextlib
import http.client
import json
import math
import os
from pathlib import Path
import re
import selectors
import signal
import sqlite3
import subprocess
import sys
import tempfile
import time

from parity_cases import (DEVICES, cli_scenario, hook_scenario,
                          http_scenario, interchange, require)
from parity_resources import compare_resources


TABLES = ("devices", "leases", "lease_events", "lease_runs", "waiters", "requests", "settings")
TIMESTAMPS = {"now", "at", "acquired_at", "expires_at", "released_at", "created_at", "decided_at",
              "started_at", "finished_at", "since", "cleanup_retry_at", "checked_at"}
DURATIONS = {"wait_seconds", "runtime_seconds", "lease_seconds"}
PIDS = {"pid", "owner_pid"}


def canonical(value, root, key=""):
    """Keep every deterministic value; replace only validated per-invocation observations.

    Nullability, container shape, IDs, event order, exit codes, statuses, configuration,
    and device metadata are never discarded. SQLite page allocation is not portable.
    """
    if value is None:
        return None
    if key == "context" and isinstance(value, str):
        value = json.loads(value)
    if isinstance(value, dict):
        return {k: canonical(v, root, k) for k, v in value.items()}
    if isinstance(value, list):
        return [canonical(v, root, key) for v in value]
    if key in TIMESTAMPS | DURATIONS:
        if isinstance(value, bool) or not isinstance(value, (int, float)) or not math.isfinite(value) or value < 0:
            raise AssertionError(f"invalid measured {key}: {value!r}")
        if key in TIMESTAMPS and key != "cleanup_retry_at" and value == 0:
            raise AssertionError(f"zero timestamp {key}")
        return "<zero>" if value == 0 else "<positive>"
    if key in PIDS:
        if isinstance(value, bool) or not isinstance(value, int) or value <= 0:
            raise AssertionError(f"invalid process identity {key}: {value!r}")
        return "<pid>"
    if key == "pid_start":
        if not isinstance(value, str) or not value:
            raise AssertionError(f"invalid pid_start: {value!r}")
        return "<process-start>"
    if key == "size_bytes":
        if not isinstance(value, int) or value <= 0 or value % 512:
            raise AssertionError(f"invalid SQLite page size: {value!r}")
        return "<sqlite-pages>"
    if isinstance(value, str):
        return value.replace(str(root), "<fixture>")
    return value


def read_until(process, predicate, timeout=10):
    """Read a bounded readiness announcement without blocking on buffered readline()."""
    deadline = time.monotonic() + timeout
    received = b""
    with selectors.DefaultSelector() as selector:
        selector.register(process.stdout, selectors.EVENT_READ)
        while time.monotonic() < deadline:
            for key, _ in selector.select(max(0, deadline - time.monotonic())):
                chunk = os.read(key.fd, 65536)
                if not chunk:
                    raise AssertionError(f"process exited before readiness: {received!r}")
                received += chunk
                match = predicate(received)
                if match:
                    return match
    raise AssertionError(f"process did not announce readiness: {received!r}")


def stop(process):
    """Stop only this CLI; run's owner is allowed to reap its private child group first."""
    if process.poll() is None:
        process.send_signal(signal.SIGTERM)
    try:
        return process.communicate(timeout=6)
    except subprocess.TimeoutExpired:
        process.kill()
        output = process.communicate(timeout=3)
        raise AssertionError(f"CLI did not stop after SIGTERM: {output!r}") from None


class Client:
    """One executable plus a fake-only fixture; with_command shares its SQLite state."""

    def __init__(self, command, root, baseline):
        self.command = list(command)
        self.root = root
        self.fake = root / "devices.json"
        self.db = root / "state" / "devlease.db"
        root.mkdir(parents=True, exist_ok=True)
        (root / "home").mkdir(exist_ok=True)
        self.fake.write_text(json.dumps(DEVICES))
        self.env = {
            "PATH": os.defpath, "HOME": str(root / "home"), "TMPDIR": str(root),
            "DEVLEASE_DIR": str(self.db.parent), "DEVLEASE_FAKE_FILE": str(self.fake),
            "DEVLEASE_HOLDER": "parity", "PYTHONPATH": str(baseline / "src"),
            "PYTHONUNBUFFERED": "1", "PYTHONDONTWRITEBYTECODE": "1", "PYTHONNOUSERSITE": "1",
            "LC_ALL": "C", "LANG": "C", "TZ": "UTC",
            "ANDROID_HOME": str(root / "sdk"), "ANDROID_SDK_ROOT": str(root / "sdk"),
            "ANDROID_AVD_HOME": str(root / "avds"),
            "XDG_CACHE_HOME": str(root / "cache"), "XDG_CONFIG_HOME": str(root / "config"),
            "XDG_DATA_HOME": str(root / "data"), "XDG_STATE_HOME": str(root / "xdg-state"),
        }
        if directory := os.getenv("GOCOVERDIR"):
            self.env["GOCOVERDIR"] = directory

    def with_command(self, command):
        # Do not recreate or rewrite the shared device fixture.
        other = object.__new__(Client)
        other.__dict__ = {**self.__dict__, "command": list(command)}
        return other

    def canonical(self, value):
        return canonical(value, self.root)

    def invoke(self, *args, code=0, input=None, timeout=15):
        result = subprocess.run([*self.command, *args], cwd=self.root, env=self.env,
                                input=input, text=True, capture_output=True, timeout=timeout)
        if result.returncode != code:
            raise AssertionError(f"{self.command} {args}: exit {result.returncode}, expected {code}\n"
                                 f"stdout: {result.stdout}\nstderr: {result.stderr}")
        return result

    def json(self, *args, code=0):
        result = self.invoke(*args, code=code)
        if result.stderr:
            raise AssertionError(f"unexpected stderr for {args}: {result.stderr}")
        return json.loads(result.stdout)

    @contextlib.contextmanager
    def process(self, *args):
        with tempfile.TemporaryFile() as errors:
            process = subprocess.Popen([*self.command, *args], cwd=self.root, env=self.env,
                                       stdout=subprocess.PIPE, stderr=errors, bufsize=0)
            try:
                yield process
            finally:
                stop(process)

    @contextlib.contextmanager
    def server(self):
        # Python's `args.port or configured_port` ignores --port 0: configure 0 first.
        self.json("config", "port", "0")
        with self.process("serve") as process:
            url = read_until(process, lambda data: re.search(rb"http://127\.0\.0\.1:(\d+)\r?\n", data))
            port = int(url.group(1))
            if not 0 < port < 65536:
                raise AssertionError(f"invalid announced port {port}")
            yield Server(port, process)

    def check_database(self):
        with sqlite3.connect(self.db) as con:
            require(con.execute("PRAGMA integrity_check").fetchall(), [("ok",)], "SQLite integrity")
            require(con.execute("PRAGMA foreign_key_check").fetchall(), [], "SQLite foreign keys")
            require(con.execute("PRAGMA user_version").fetchone()[0], 2, "SQLite schema version")
            require(con.execute("PRAGMA journal_mode").fetchone()[0], "wal", "SQLite WAL mode")
            for context, in con.execute("SELECT context FROM leases WHERE context IS NOT NULL"):
                require(json.loads(context)["cwd"], str(self.root), "stored launch directory")
            for reason, exit_code, runtime in con.execute("SELECT reason,exit_code,runtime_seconds FROM lease_runs"):
                if reason == "command-exited":
                    if exit_code is None or runtime is None or runtime < 0:
                        raise AssertionError("incomplete stored run result")

    def database(self):
        self.check_database()
        result = {}
        with sqlite3.connect(self.db) as con:
            con.row_factory = sqlite3.Row
            for table in TABLES:
                rows = [dict(row) for row in con.execute(f"SELECT * FROM {table} ORDER BY 1")]
                for row in rows:
                    if table == "settings" and row["key"] in ("last_prune", "synced_ios", "synced_android"):
                        measured = float(row["value"])
                        if not math.isfinite(measured) or measured <= 0:
                            raise AssertionError(f"invalid maintenance timestamp {row!r}")
                        row["value"] = "<maintenance-at>"
                # Compare the schema's actual column set even when a table has no rows.
                columns = sorted(row[1] for row in con.execute(f"PRAGMA table_info({table})"))
                result[table] = {"columns": columns, "rows": self.canonical(rows)}
        return result


class Server:
    def __init__(self, port, process):
        self.port = port
        self.process = process

    def request(self, method, path, headers, status, raw=False, payload=None):
        connection = http.client.HTTPConnection("127.0.0.1", self.port, timeout=10)
        try:
            data = json.dumps(payload if payload is not None else {}).encode() if method == "POST" else None
            connection.request(method, path, body=data, headers=headers)
            response = connection.getresponse()
            body = response.read()
            require(response.status, status, f"HTTP {method} {path}: {body!r}")
            response_headers = {k.lower(): v for k, v in response.getheaders()}
            if not raw and "application/json" not in response_headers.get("content-type", ""):
                raise AssertionError("API response is not JSON")
            return (body if raw else json.loads(body)), response_headers
        finally:
            connection.close()


def compare(label, baseline, candidate):
    """Show the complete first differing observation, rather than only a key mismatch."""
    if baseline != candidate:
        while type(baseline) is type(candidate) and isinstance(baseline, (dict, list, tuple)):
            if len(baseline) != len(candidate) or isinstance(baseline, dict) and baseline.keys() != candidate.keys():
                break
            keys = baseline if isinstance(baseline, dict) else range(len(baseline))
            index = next(k for k in keys if baseline[k] != candidate[k])
            label += f"[{index!r}]"
            baseline, candidate = baseline[index], candidate[index]
        raise AssertionError(f"{label} differs: Python={baseline!r}, Go={candidate!r}")
    print(f"PASS {label}", flush=True)


def parse_args():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--baseline", required=True, type=Path, help="Python 6cc9d40 checkout containing src/devlease")
    parser.add_argument("--binary", type=Path, default=Path(__file__).resolve().parents[1] / "devlease",
                        help="Go executable (default: absolute project-root devlease)")
    parser.add_argument("--resource-binary", type=Path,
                        help="uninstrumented Go executable for resource measurements")
    parser.add_argument("--samples", type=int, default=7, help="paired hook samples (minimum 3)")
    parser.add_argument("--max-time-ratio", type=float, default=1.5, help="maximum Go/Python median hook latency")
    parser.add_argument("--max-rss-ratio", type=float, default=1.5,
                        help="maximum Go/Python peak and idle process-tree RSS ratios")
    args = parser.parse_args()
    args.baseline = args.baseline.resolve()
    args.binary = args.binary.resolve()
    if not (args.baseline / "src" / "devlease" / "__main__.py").is_file():
        parser.error("--baseline must contain src/devlease/__main__.py")
    if not args.binary.is_file() or not os.access(args.binary, os.X_OK):
        parser.error("--binary must be an executable file; build the Go CLI first")
    if args.resource_binary is not None:
        args.resource_binary = args.resource_binary.resolve()
        if not args.resource_binary.is_file() or not os.access(args.resource_binary, os.X_OK):
            parser.error("--resource-binary must be an executable file")
    if args.samples < 3:
        parser.error("--samples must be at least 3")
    if not all(math.isfinite(v) and v > 0 for v in (args.max_time_ratio, args.max_rss_ratio)):
        parser.error("resource ratios must be finite and positive")
    if sys.platform not in ("darwin", "linux"):
        parser.error("resource measurements support macOS and Linux only")
    return args


def main():
    args = parse_args()
    python = [sys.executable, "-u", "-B", "-m", "devlease"]
    go = [str(args.binary)]
    with tempfile.TemporaryDirectory(prefix="devlease-parity-") as temporary:
        # Both CLIs record the physical cwd, including macOS /var -> /private/var.
        root = Path(temporary).resolve()

        def pair(label):
            return (Client(python, root / label / "python", args.baseline),
                    Client(go, root / label / "go", args.baseline))

        for label, scenario in (("CLI, SQLite and journal", cli_scenario),
                                ("HTTP", http_scenario), ("Bash guard", hook_scenario)):
            baseline, candidate = pair(label.replace(" ", "-"))
            compare(label, scenario(baseline), scenario(candidate))
        for label, first, second in (("Python → Go SQLite", python, go), ("Go → Python SQLite", go, python)):
            writer = Client(first, root / label, args.baseline)
            interchange(writer, writer.with_command(second))
            print(f"PASS {label}", flush=True)
        baseline, candidate = pair("resources")
        if args.resource_binary is not None:
            candidate = candidate.with_command([str(args.resource_binary)])
            for client in (baseline, candidate):
                client.env.pop("GOCOVERDIR", None)
        compare_resources(baseline, candidate, args, read_until)
    print("PASS parity gate (fake devices only)", flush=True)
    return 0


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except (AssertionError, OSError, ValueError, sqlite3.Error, subprocess.SubprocessError) as error:
        print(f"FAIL parity: {error}", file=sys.stderr, flush=True)
        raise SystemExit(1) from None
