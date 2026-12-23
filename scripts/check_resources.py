#!/usr/bin/env python3
"""Measure an uninstrumented Go CLI, optionally gating against a deployed Go binary.

All commands use fake devices and fresh temporary registry, home and cache paths.
Without --baseline-binary, measurements are validated and reported without ratios.
"""

import argparse
import contextlib
import json
import math
import os
from pathlib import Path
import re
import selectors
import signal
import sqlite3
import statistics
import subprocess
import sys
import tempfile
import time


HOOK_EVENT = json.dumps({"tool_name": "Bash", "tool_input": {"command": "printf resources"}})
ACQUIRE = ("acquire", "--kind", "ios", "--ttl", "1m", "--wait", "0")
DEVICES = {"devices": [
    {"kind": "ios", "native_id": "RESOURCE-IOS", "name": "Resource Phone",
     "profile": "phone", "os": "27.0"},
]}


def read_until(process, pattern):
    deadline = time.monotonic() + 10
    received = b""
    with selectors.DefaultSelector() as selector:
        selector.register(process.stdout, selectors.EVENT_READ)
        while time.monotonic() < deadline:
            for key, _ in selector.select(max(0, deadline - time.monotonic())):
                chunk = os.read(key.fd, 65536)
                if not chunk:
                    raise AssertionError(f"CLI exited before readiness: {received!r}")
                received += chunk
                match = re.search(pattern, received)
                if match:
                    return match
    raise AssertionError(f"CLI did not announce readiness: {received!r}")


def stop(process):
    # Let run's owner stop and reap its private supervisor/child group first.
    if process.poll() is None:
        process.send_signal(signal.SIGTERM)
    try:
        process.communicate(timeout=6)
    except subprocess.TimeoutExpired:
        process.kill()
        process.communicate(timeout=3)
        raise AssertionError("CLI did not stop after SIGTERM") from None


class Client:
    def __init__(self, binary, root):
        self.binary = str(binary)
        self.root = root
        root.mkdir(parents=True)
        (root / "home").mkdir()
        fake = root / "devices.json"
        fake.write_text(json.dumps(DEVICES))
        self.db = root / "state" / "devlease.db"
        # Do not inherit host registry, device SDK, coverage or nested-run settings.
        self.env = {
            "PATH": os.defpath, "HOME": str(root / "home"), "TMPDIR": str(root),
            "DEVLEASE_DIR": str(self.db.parent), "DEVLEASE_FAKE_FILE": str(fake),
            "DEVLEASE_HOLDER": "resources", "LC_ALL": "C", "LANG": "C", "TZ": "UTC",
            "ANDROID_HOME": str(root / "sdk"), "ANDROID_SDK_ROOT": str(root / "sdk"),
            "ANDROID_AVD_HOME": str(root / "avds"),
            "XDG_CACHE_HOME": str(root / "cache"), "XDG_CONFIG_HOME": str(root / "config"),
            "XDG_DATA_HOME": str(root / "data"), "XDG_STATE_HOME": str(root / "xdg-state"),
        }

    def invoke(self, *args, input=None):
        result = subprocess.run([self.binary, *args], cwd=self.root, env=self.env,
                                input=input, text=True, capture_output=True, timeout=15)
        if result.returncode or result.stderr:
            raise AssertionError(f"{self.binary} {args}: exit {result.returncode}\n"
                                 f"stdout: {result.stdout}\nstderr: {result.stderr}")
        return result.stdout

    def json(self, *args):
        return json.loads(self.invoke(*args))

    @contextlib.contextmanager
    def process(self, *args):
        with tempfile.TemporaryFile() as errors:
            process = subprocess.Popen([self.binary, *args], cwd=self.root, env=self.env,
                                       stdout=subprocess.PIPE, stderr=errors, bufsize=0)
            try:
                yield process
            finally:
                stop(process)

    def check_clean(self):
        state = self.json("status", "--json")
        if state["waiters"] or any(device["lease"] is not None for device in state["devices"]):
            raise AssertionError("scenario left an active lease or queue entry")
        if list(self.db.parent.glob("process-*.json")):
            raise AssertionError("scenario left an owned process group")


def validate(label, value, *, zero=False):
    if not math.isfinite(value) or value < 0 or (not zero and value == 0):
        raise AssertionError(f"{label}: invalid measurement {value!r}")
    return value


def peak_hook_rss(client):
    """Use this exact child's wait4 peak: Darwin bytes, Linux KiB.

    posix_spawn avoids charging the driver's forked Python heap to a small Go CLI.
    Temporary stdio avoids pipe deadlocks while wait4 owns reaping.
    """
    with tempfile.TemporaryFile() as source, tempfile.TemporaryFile() as output, tempfile.TemporaryFile() as errors:
        source.write(HOOK_EVENT.encode())
        source.seek(0)
        command = [client.binary, "hook", "pretool"]
        actions = [(os.POSIX_SPAWN_DUP2, source.fileno(), 0),
                   (os.POSIX_SPAWN_DUP2, output.fileno(), 1),
                   (os.POSIX_SPAWN_DUP2, errors.fileno(), 2)]
        pid = os.posix_spawn(command[0], command, client.env, file_actions=actions)
        reaped = False
        deadline = time.monotonic() + 15
        try:
            while True:
                waited, status, usage = os.wait4(pid, os.WNOHANG)
                if waited:
                    reaped = True
                    code = os.waitstatus_to_exitcode(status)
                    break
                if time.monotonic() >= deadline:
                    raise subprocess.TimeoutExpired(command, 15)
                time.sleep(.002)
        finally:
            if not reaped:
                os.kill(pid, signal.SIGKILL)
                os.waitpid(pid, 0)
        output.seek(0)
        errors.seek(0)
        stdout, stderr = output.read(), errors.read()
        if code or stdout or stderr:
            raise AssertionError(f"peak RSS hook failed ({code}): {stdout!r} {stderr!r}")
        return validate("Bash hook peak RSS KiB", usage.ru_maxrss / (1024 if sys.platform == "darwin" else 1))


def hook_sample(client):
    started = time.perf_counter()
    output = client.invoke("hook", "pretool", input=HOOK_EVENT)
    elapsed_ms = validate("Bash hook ms", (time.perf_counter() - started) * 1000)
    if output:
        raise AssertionError("fast Bash hook emitted output")
    return elapsed_ms, peak_hook_rss(client)


def cpu_seconds(text):
    """Decode ps's [[days-]hours:]minutes:seconds[.fraction]."""
    days = 0
    if "-" in text:
        prefix, text = text.split("-", 1)
        days = int(prefix)
    result = 0
    for part in text.split(":"):
        result = result * 60 + float(part)
    return validate("ps CPU seconds", days * 86400 + result, zero=True)


def process_tree(pid):
    """Sum the live CLI and descendants identically for both Go binaries."""
    result = subprocess.run(["/bin/ps", "-axo", "pid=,ppid=,rss=,time="],
                            capture_output=True, text=True, timeout=5,
                            env={"PATH": os.defpath, "LC_ALL": "C"})
    if result.returncode:
        raise AssertionError(f"cannot measure process-tree RSS: {result.stderr}")
    rows = {}
    for line in result.stdout.splitlines():
        fields = line.split()
        if len(fields) == 4:
            child, parent, rss, cpu = fields
            rows[int(child)] = (int(parent), int(rss), cpu_seconds(cpu))
    members = {pid}
    while True:
        expanded = members | {child for child, (parent, _, _) in rows.items() if parent in members}
        if expanded == members:
            break
        members = expanded
    if pid not in rows:
        raise AssertionError("idle CLI exited before resource sampling")
    rss = sum(rows[p][1] for p in members)
    cpu = sum(rows[p][2] for p in members)
    return validate("process-tree RSS KiB", rss), cpu


def idle_sample(process):
    # Actual CLI readiness precedes this short settling interval.
    time.sleep(.1)
    samples = []
    for index in range(5):
        if index:
            time.sleep(.1)
        if process.poll() is not None:
            raise AssertionError(f"idle CLI unexpectedly exited: {process.returncode}")
        rss, cpu = process_tree(process.pid)
        samples.append((rss, cpu, time.monotonic()))
    cpu_rate = (samples[-1][1] - samples[0][1]) / (samples[-1][2] - samples[0][2])
    return statistics.median(sample[0] for sample in samples), validate("idle CPU seconds/second", cpu_rate, zero=True)


def queue_ready(client, process):
    deadline = time.monotonic() + 10
    while time.monotonic() < deadline:
        if process.poll() is not None:
            raise AssertionError("queued acquire exited before queue registration")
        with contextlib.closing(sqlite3.connect(client.db, timeout=.2)) as con:
            count = con.execute("SELECT count(*) FROM waiters WHERE pid=?", (process.pid,)).fetchone()[0]
        if count == 1:
            return
        time.sleep(.01)
    raise AssertionError("queued acquire did not register a waiter")


def measure_idle(client, scenario):
    if scenario == "serve":
        with client.process("serve") as process:
            read_until(process, rb"http://127\.0\.0\.1:[0-9]+\r?\n")
            result = idle_sample(process)
    elif scenario == "run":
        # A harmless real child includes the owner, supervisor and child in tree RSS.
        with client.process("run", "--kind", "ios", "--ttl", "1m", "--wait", "0", "--",
                            "/bin/sh", "-c", "printf 'RESOURCE-READY\\n'; exec /bin/sleep 30") as process:
            read_until(process, rb"RESOURCE-READY\r?\n")
            result = idle_sample(process)
    else:
        held = client.json(*ACQUIRE)
        try:
            with client.process("acquire", "--kind", "ios", "--ttl", "1m", "--wait", "30s") as process:
                queue_ready(client, process)
                result = idle_sample(process)
        finally:
            client.json("release", str(held["lease"]))
    client.check_clean()
    return result


def report(label, values, maximum=None):
    candidate = values[-1]
    if len(values) == 1:
        print(f"RESOURCE {label}: candidate={candidate:.3f}", flush=True)
        return
    baseline = values[0]
    ratio = validate(f"{label} ratio", candidate / baseline)
    print(f"RESOURCE {label}: baseline={baseline:.3f}, candidate={candidate:.3f}, "
          f"ratio={ratio:.3f}, limit={maximum:.3f}", flush=True)
    if ratio > maximum:
        raise AssertionError(f"{label} regressed: candidate/baseline={ratio:.3f} > {maximum:.3f}")


def measure(clients, args):
    for client in clients:
        client.json("config", "port", "0")
        client.json("config", "min_free_gb", "0")
        client.json("status", "--json")
        if client.invoke("hook", "pretool", input=HOOK_EVENT):
            raise AssertionError("fast Bash hook emitted output")

    def collect(sample, count):
        samples = [[] for _ in clients]
        for index in range(count):
            order = range(len(clients)) if index % 2 == 0 else reversed(range(len(clients)))
            for side in order:
                samples[side].append(sample(clients[side]))
        return samples

    hooks = collect(hook_sample, args.samples)
    for label, column, limit in (("Bash hook median ms", 0, args.max_time_ratio),
                                 ("Bash hook peak RSS KiB", 1, args.max_rss_ratio)):
        report(label, [statistics.median(sample[column] for sample in side) for side in hooks], limit)
    for scenario in ("serve", "run", "queue"):
        samples = collect(lambda client: measure_idle(client, scenario), 3)
        report(f"idle {scenario} process-tree RSS KiB",
               [statistics.median(sample[0] for sample in side) for side in samples], args.max_rss_ratio)
        cpu = [statistics.median(sample[1] for sample in side) for side in samples]
        labels = ("candidate",) if len(clients) == 1 else ("baseline", "candidate")
        print(f"RESOURCE idle {scenario} CPU seconds/second: "
              + ", ".join(f"{label}={value:.4f}" for label, value in zip(labels, cpu))
              + " (diagnostic; ps counters may round to zero)", flush=True)
    print("PASS relative resource gates" if len(clients) == 2 else "PASS standalone resource measurements", flush=True)


def parse_args():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", required=True, type=Path, help="uninstrumented candidate Go executable")
    parser.add_argument("--baseline-binary", type=Path, help="optional uninstrumented deployed Go executable")
    parser.add_argument("--samples", type=int, default=7, help="hook samples per binary (minimum 3)")
    parser.add_argument("--max-time-ratio", type=float, default=1.5, help="maximum candidate/baseline median hook latency")
    parser.add_argument("--max-rss-ratio", type=float, default=1.5, help="maximum candidate/baseline RSS ratios")
    args = parser.parse_args()
    for option in ("binary", "baseline_binary"):
        path = getattr(args, option)
        if path is not None:
            path = path.resolve()
            if not path.is_file() or not os.access(path, os.X_OK):
                parser.error(f"--{option.replace('_', '-')} must be an executable file")
            setattr(args, option, path)
    if args.samples < 3:
        parser.error("--samples must be at least 3")
    if not all(math.isfinite(value) and value > 0 for value in (args.max_time_ratio, args.max_rss_ratio)):
        parser.error("resource ratios must be finite and positive")
    if sys.platform not in ("darwin", "linux"):
        parser.error("resource measurements support macOS and Linux only")
    return args


def main():
    args = parse_args()
    with tempfile.TemporaryDirectory(prefix="devlease-resources-") as temporary:
        root = Path(temporary).resolve()
        clients = []
        if args.baseline_binary is not None:
            clients.append(Client(args.baseline_binary, root / "baseline"))
        clients.append(Client(args.binary, root / "candidate"))
        # posix_spawn also inherits a temporary cwd, never the caller's checkout.
        with contextlib.chdir(root):
            measure(clients, args)


if __name__ == "__main__":
    main()
