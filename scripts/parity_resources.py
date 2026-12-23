"""Paired relative resource checks using the same OS measurement for both CLIs."""

import json
import os
import signal
import sqlite3
import statistics
import subprocess
import sys
import tempfile
import time

from parity_cases import ACQUIRE, RUN


HOOK_EVENT = json.dumps({"tool_name": "Bash", "tool_input": {"command": "printf parity"}})


def ratio_check(label, baseline, candidate, maximum):
    if baseline <= 0 or candidate <= 0:
        raise AssertionError(f"{label}: measurement must be positive: Python={baseline}, Go={candidate}")
    ratio = candidate / baseline
    print(f"RESOURCE {label}: Python={baseline:.3f}, Go={candidate:.3f}, ratio={ratio:.3f}, limit={maximum:.3f}",
          flush=True)
    if ratio > maximum:
        raise AssertionError(f"{label} regressed: Go/Python={ratio:.3f} > {maximum:.3f}")


def peak_hook_rss(client):
    """Collect this exact child's wait4 peak, without a time(1) package or cumulative rusage.

    Darwin reports ru_maxrss in bytes; Linux reports KiB. posix_spawn avoids charging
    the driver's forked Python heap to a small Go CLI. Both hooks inherit the same
    caller directory here; all registry paths still come from the isolated environment.
    Temporary stdio avoids pipe deadlocks while wait4 owns reaping.
    """
    with tempfile.TemporaryFile() as source, tempfile.TemporaryFile() as output, tempfile.TemporaryFile() as errors:
        source.write(HOOK_EVENT.encode())
        source.seek(0)
        command = [*client.command, "hook", "pretool"]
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
        return usage.ru_maxrss / (1024 if sys.platform == "darwin" else 1)


def hook_sample(client):
    """Time the normal CLI path; measure the same invocation's peak separately."""
    started = time.perf_counter()
    result = client.invoke("hook", "pretool", input=HOOK_EVENT)
    elapsed_ms = (time.perf_counter() - started) * 1000
    if result.stdout or result.stderr:
        raise AssertionError("fast Bash hook emitted output")
    return elapsed_ms, peak_hook_rss(client)


def cpu_seconds(text):
    """Decode ps's [[days-]hours:]minutes:seconds[.fraction] on macOS and Linux."""
    days = 0
    if "-" in text:
        prefix, text = text.split("-", 1)
        days = int(prefix)
    parts = [float(part) for part in text.split(":")]
    result = 0
    for part in parts:
        result = result * 60 + part
    return days * 86400 + result


def process_tree(pid):
    """Sum live CLI and descendants identically; do not compare one CLI's children to one parent."""
    result = subprocess.run(["/bin/ps", "-axo", "pid=,ppid=,rss=,time="],
                            capture_output=True, text=True, timeout=5,
                            env={"PATH": "/usr/bin:/bin", "LC_ALL": "C"})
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
    return sum(rows[p][1] for p in members if p in rows), sum(rows[p][2] for p in members if p in rows)


def idle_sample(process):
    # Readiness is established by the actual CLI before this short settling interval.
    time.sleep(.1)
    rss_samples = []
    cpu_samples = []
    started = time.monotonic()
    for _ in range(5):
        if process.poll() is not None:
            raise AssertionError(f"idle CLI unexpectedly exited: {process.returncode}")
        rss, cpu = process_tree(process.pid)
        rss_samples.append(rss)
        cpu_samples.append(cpu)
        time.sleep(.1)
    duration = time.monotonic() - started
    return statistics.median(rss_samples), max(0, cpu_samples[-1] - cpu_samples[0]) / duration


def queue_ready(client, process):
    deadline = time.monotonic() + 10
    while time.monotonic() < deadline:
        if process.poll() is not None:
            raise AssertionError("queued acquire exited before queue registration")
        with sqlite3.connect(client.db, timeout=.2) as con:
            count = con.execute("SELECT count(*) FROM waiters WHERE pid=?", (process.pid,)).fetchone()[0]
        if count == 1:
            return
        time.sleep(.01)
    raise AssertionError("queued acquire did not register a waiter")


def measure_idle(client, scenario, read_until):
    if scenario == "serve":
        with client.server() as server:
            return idle_sample(server.process)
    if scenario == "run":
        # Fake lease, real harmless child: include the owner, supervisor and child RSS.
        child = "import time; print('PARITY-READY', flush=True); time.sleep(30)"
        with client.process(*RUN, sys.executable, "-I", "-u", "-c", child) as process:
            read_until(process, lambda data: b"PARITY-READY\n" in data)
            result = idle_sample(process)
        # Termination must finish lifecycle cleanup before the next scenario.
        if client.json("status", "--json")["waiters"]:
            raise AssertionError("run left a queue entry")
        return result
    held = client.json(*ACQUIRE)
    try:
        with client.process("acquire", "--kind", "ios", "--ttl", "1m", "--wait", "30s") as process:
            queue_ready(client, process)
            result = idle_sample(process)
        if client.json("status", "--json")["waiters"]:
            raise AssertionError("interrupted acquire left a queue entry")
        return result
    finally:
        client.json("release", str(held["lease"]))


def compare_resources(baseline, candidate, args, read_until):
    """Gate medians of paired samples; report idle CPU without ratios against rounded zero.

    Idle RSS includes live descendants for both implementations. ps CPU counters are
    coarsely rounded on Linux, so CPU is diagnostic rather than a misleading hard gate.
    All timing limits are relative; readiness timeouts are hang protection, not budgets.
    """
    for client in (baseline, candidate):
        client.json("status", "--json")
        client.invoke("hook", "pretool", input=HOOK_EVENT)
    samples = [[], []]
    for index in range(args.samples):
        # Alternate order to avoid consistently charging cache/thermal changes to one CLI.
        for side in ((0, 1) if index % 2 == 0 else (1, 0)):
            samples[side].append(hook_sample((baseline, candidate)[side]))
    for label, column, limit in (("Bash hook median ms", 0, args.max_time_ratio),
                                 ("Bash hook peak RSS KiB", 1, args.max_rss_ratio)):
        values = [statistics.median(sample[column] for sample in side) for side in samples]
        ratio_check(label, *values, limit)
    for scenario in ("serve", "run", "queue"):
        measurements = [[], []]
        for index in range(3):
            for side in ((0, 1) if index % 2 == 0 else (1, 0)):
                measurements[side].append(measure_idle((baseline, candidate)[side], scenario, read_until))
        memory = [statistics.median(value[0] for value in side) for side in measurements]
        ratio_check(f"idle {scenario} process-tree RSS KiB", *memory, args.max_rss_ratio)
        cpu = [statistics.median(value[1] for value in side) for side in measurements]
        print(f"RESOURCE idle {scenario} CPU seconds/second: Python={cpu[0]:.4f}, Go={cpu[1]:.4f} "
              "(diagnostic; ps counters may round to zero)", flush=True)
    print("PASS relative resource gates", flush=True)
