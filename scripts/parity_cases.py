"""Black-box regression scenarios shared by the Python/Go parity entrypoint."""

import json
import os
import sqlite3
import sys


DEVICES = {"devices": [
    {"kind": "ios", "native_id": "PARITY-IOS", "name": "Parity Phone",
     "profile": "phone", "os": "27.0"},
    {"kind": "android", "native_id": "Parity_Pixel", "name": "Parity Pixel",
     "profile": "phone", "os": "35"},
]}
DEFAULTS = {"max_ttl": 1800, "limit_ios": 2, "limit_android": 2,
            "max_devices_ios": 8, "max_devices_android": 4, "min_free_gb": 20,
            "history_retention_days": 14, "port": 7788}
REQUEST = ("request-device", "--kind", "ios", "--name", "New Phone",
           "--profile", "new-model", "--os", "27.0", "--reason", "parity request")
ACQUIRE = ("acquire", "--kind", "ios", "--ttl", "5m", "--wait", "0")
RUN = ("run", "--kind", "ios", "--ttl", "1m", "--wait", "0", "--")


def require(value, expected, label):
    if value != expected:
        raise AssertionError(f"{label}: expected {expected!r}, got {value!r}")


def cli_scenario(client):
    """Assert concrete values as well as collecting the complete JSON transcript."""
    transcript = []

    def call(*args, code=0):
        value = client.json(*args, code=code)
        transcript.append((args, code, client.canonical(value)))
        return value

    require(call("config"), DEFAULTS, "default settings")
    for key, value in (("port", 0), ("min_free_gb", 0), ("max_devices_ios", 1)):
        require(call("config", key, str(value)), {key: value}, "updated setting")
    state = call("status", "--json")
    require([(d["kind"], d["native_id"], d["lease"]) for d in state["devices"]],
            [("android", "Parity_Pixel", None), ("ios", "PARITY-IOS", None)], "inventory")
    require(state["waiters"], [], "empty queue")
    require(state["history"], [], "empty history")
    require(state["requests"], [], "empty requests")
    transcript.append(("status text", client.invoke("status").stdout))
    require(client.invoke("list").stdout, client.invoke("status").stdout, "list alias")

    for args, code in [
        (("acquire", "--kind", "ios", "--ttl", "0"), 2),
        (("acquire", "--kind", "ios", "--ttl", "nan"), 2),
        (("acquire", "--kind", "ios", "--ttl", "1801"), 2),
        (("acquire", "--kind", "ios", "--ttl", "1m", "--wait", "-1"), 2),
        (("acquire", "--kind", "ios", "--ttl", "1m", "--device", "absent", "--wait", "0"), 3),
        (("history", "--limit", "0"), 2),
        (("requests", "approve"), 2),
        (("release", "999"), 2),
        (("config", "unknown"), 2),
        (("config", "history_retention_days", "0"), 2),
        (("run", "--kind", "ios", "--ttl", "1m"), 2),
    ]:
        result = client.invoke(*args, code=code)
        if not result.stderr.strip() or result.stdout.strip():
            raise AssertionError(f"{args}: error must be on stderr only: {result}")
        transcript.append((args, code))

    lease = call(*ACQUIRE, "--boot", "--note", "parity lease")
    require({k: lease[k] for k in ("lease", "kind", "device", "id", "serial", "profile", "os", "holder",
                                 "released_at", "end_reason", "cleanup_pending", "cleanup_error")},
            {"lease": 1, "kind": "ios", "device": "Parity Phone", "id": "PARITY-IOS",
             "serial": "PARITY-IOS", "profile": "phone", "os": "27.0", "holder": "parity",
             "released_at": None, "end_reason": None, "cleanup_pending": False, "cleanup_error": None},
            "lease deterministic values")
    call("status", "--json")
    client.invoke(*ACQUIRE, code=75)
    renewed = call("renew", "1", "--ttl", "10m")
    if renewed["expires_at"] <= lease["expires_at"]:
        raise AssertionError("renewal did not extend expiry")
    released = call("release", "1")
    require((released["end_reason"], released["cleanup_pending"]), ("released", False), "release")
    call("release", "1")
    client.invoke("renew", "1", "--ttl", "1m", code=2)

    android = call("acquire", "--kind", "android", "--ttl", "1m", "--wait", "0", "--boot")
    require((android["id"], android["serial"]), ("Parity_Pixel", "emulator-5554"), "Android serial")
    call("release", str(android["lease"]))

    child = ("import json,os,sys; print(json.dumps({k:os.environ[k] for k in "
             "('DEVLEASE_DEVICE','DEVLEASE_SERIAL','DEVLEASE_LEASE')})); sys.exit(7)")
    run = client.invoke(*RUN, sys.executable, "-I", "-c", child, code=7)
    require(json.loads(run.stdout), {"DEVLEASE_DEVICE": "PARITY-IOS", "DEVLEASE_SERIAL": "PARITY-IOS",
                                    "DEVLEASE_LEASE": "3"}, "run environment and exit propagation")
    history = call("history", "--json")
    require([r["id"] for r in history], [3, 2, 1], "history order")
    require([r["end_reason"] for r in history], ["released"] * 3, "history end reasons")
    require(history[0]["runs"][0]["reason"], "command-exited", "run outcome")
    require(history[0]["runs"][0]["exit_code"], 7, "stored child exit")
    require(history[0]["runs"][0]["borrowed"], False, "owned run")
    for record in history:
        if not record["acquired_at"] <= record["released_at"] < record["expires_at"]:
            raise AssertionError(f"invalid lease timeline: {record}")
        times = [event["at"] for event in record["events"]]
        require(times, sorted(times), "journal chronology")
        if record["wait_seconds"] is None or record["wait_seconds"] < 0:
            raise AssertionError("lease history lost queue timing")
    require([e["event"] for e in history[2]["events"]],
            ["acquired", "boot-completed", "renewed", "released", "cleanup-completed"], "lease journal")
    require(len(call("history", "--json", "--limit", "1")), 1, "history limit")

    exists = call("request-device", "--kind", "ios", "--name", "Parity Phone",
                  "--profile", "phone", "--os", "27.0", "--reason", "already exists")
    require(exists, {"status": "exists", "device": "Parity Phone", "id": "PARITY-IOS"}, "existing device")
    pending = call(*REQUEST, code=4)
    require((pending["status"], pending["request"]), ("pending", 1), "pending request")
    require(call(*REQUEST, code=4), {"status": "pending", "request": 1}, "deduplicated pending request")
    require(call("requests", "reject", "1"), {"status": "rejected", "request": 1}, "rejection")
    call(*REQUEST, code=4)
    created = call("requests", "approve", "2")
    require(created, {"status": "created", "request": 2, "device": "New Phone", "id": "New Phone"},
            "approval creates device")
    call("requests", "approve", "2")
    failure = ("request-device", "--kind", "ios", "--name", "Broken Phone", "--profile", "unavailable",
               "--os", "27.0", "--reason", "failed creation")
    call(*failure, code=4)
    failed = call("requests", "approve", "3")
    require(failed, {"status": "failed", "request": 3, "error": "system image is not installed"},
            "failed approve retains legacy exit 0")
    require(call("requests", "approve", "3"),
            {"status": "failed", "request": 3, "result": "system image is not installed"}, "repeat failed approve")
    require(call("config", "max_devices_ios", "8"), {"max_devices_ios": 8}, "enable automatic creation")
    auto_failure = call("request-device", "--kind", "ios", "--name", "Auto Broken", "--profile", "unavailable",
                        "--os", "27.0", "--reason", "automatic failure", code=1)
    require(auto_failure, {"status": "failed", "request": 4, "error": "system image is not installed"},
            "automatic failure exit and status")
    automatic = call("request-device", "--kind", "ios", "--name", "Auto Phone", "--profile", "auto-model",
                     "--os", "27.0", "--reason", "automatic creation")
    require(automatic, {"status": "created", "request": 5, "device": "Auto Phone", "id": "Auto Phone"},
            "automatic creation")
    requests = call("requests", "list")
    require([(r["id"], r["status"]) for r in requests],
            [(5, "created"), (4, "failed"), (3, "failed"), (2, "created"), (1, "rejected")],
            "stored request decisions")
    stats = call("db", "stats")
    require({k: stats[k] for k in ("devices", "leases", "lease_runs", "lease_events", "requests", "waiters")},
            {"devices": 4, "leases": 3, "lease_runs": 1, "lease_events": 14, "requests": 5, "waiters": 0},
            "database counts")
    require(call("db", "prune", "--dry-run"),
            {"leases": 0, "lease_events": 0, "lease_runs": 0, "requests": 0}, "recent data retained")
    call("db", "prune")
    transcript.append(("database before retention", client.database()))
    # Seed only timestamps in our own SQLite file; no baseline source is rewritten.
    with sqlite3.connect(client.db) as con:
        con.execute("UPDATE leases SET acquired_at=1,expires_at=2,released_at=2")
        con.execute("UPDATE lease_events SET at=2")
        con.execute("UPDATE lease_runs SET created_at=1,started_at=1,finished_at=2")
        con.execute("UPDATE requests SET created_at=1,decided_at=2")
    expected_prune = {"leases": 3, "lease_events": 14, "lease_runs": 1, "requests": 5}
    require(call("db", "prune", "--dry-run"), expected_prune, "eligible retention counts")
    require(call("db", "stats")["leases"], 3, "dry run leaves data intact")
    require(call("db", "prune"), expected_prune, "retention deletes completed history")
    require(call("history", "--json"), [], "pruned journal")
    require(call("requests", "list"), [], "pruned requests")
    next_lease = call(*ACQUIRE)
    require(next_lease["lease"], 4, "retention must not reuse lease IDs")
    call("release", "4", "--keep-booted")
    transcript.append(("database after retention", client.database()))
    transcript.append(("backend log", client.fake.with_suffix(".log").read_text()))
    return transcript


def interchange(writer, reader):
    """Alternate unmodified clients on the same live WAL database in either direction."""
    writer.json("config", "min_free_gb", "0")
    writer.json("config", "max_devices_ios", "1")
    acquired = writer.json(*ACQUIRE)
    require(reader.json("config", "min_free_gb"), {"min_free_gb": 0}, "cross-client setting")
    state = reader.json("status", "--json")
    device = next(d for d in state["devices"] if d["kind"] == "ios")
    require(device["last_lease_id"], acquired["lease"], "cross-client app generation")
    active = device["lease"]
    require((active["id"], active["holder"], active["expires_at"]),
            (acquired["lease"], "parity", acquired["expires_at"]), "cross-client active lease")
    renewed = reader.json("renew", str(acquired["lease"]), "--ttl", "10m")
    require(writer.json("history", "--json")[0]["expires_at"], renewed["expires_at"], "cross-client renewal")
    writer.json(*REQUEST, code=4)
    reader.json("requests", "reject", "1")
    require(writer.json("requests", "list")[0]["status"], "rejected", "cross-client decision")
    reader.json("release", str(acquired["lease"]))
    require(writer.canonical(writer.json("history", "--json")),
            reader.canonical(reader.json("history", "--json")), "cross-client journal")
    with writer.server() as server:
        path = f"/api/devices/{device['id']}"
        server.request("POST", path + "/start", {"X-Devlease": "1"}, 200)
        current = next(d for d in reader.json("status", "--json")["devices"] if d["kind"] == "ios")
        require((current["runtime"]["state"], current["runtime"]["serial"], current["lease"]),
                ("running", device["native_id"], None), "cross-client runtime")
        listed = reader.json("apps", "list", "--kind", "ios", "--device", device["native_id"], "--json")
        require(listed["generation"], acquired["lease"], "cross-client generation after release")
        server.request("POST", path + "/shutdown", {"X-Devlease": "1"}, 200)
    # Expiry also has to be observable across clients without a Go-specific notification.
    reader.json(*ACQUIRE)
    with sqlite3.connect(writer.db) as con:
        con.execute("UPDATE leases SET expires_at=1 WHERE released_at IS NULL")
    writer.json("status", "--json")
    require(reader.json("history", "--json")[0]["end_reason"], "expired", "cross-client expiry")
    writer.check_database()


def http_scenario(client):
    """Exercise deterministic HTTP bodies and mutation status codes, never real cache cleanup."""
    apps = [{"id": "com.example.demo", "name": "Demo", "type": "user"},
            {"id": "com.example.protected", "type": "system"}]
    client.fake.write_text(json.dumps({**DEVICES, "apps": {d["native_id"]: apps for d in DEVICES["devices"]}}))
    # Feed identical samples to both parsers, including on Linux where the
    # macOS vm_stat utility does not exist. Resource probes use a separate client.
    tools = client.root / "metrics"
    tools.mkdir()
    commands = {
        "sysctl": "echo 65536",
        "vm_stat": "echo 'Mach Virtual Memory Statistics: (page size of 16384 bytes)'\necho 'Pages free: 1.'",
        "ps": 'case "$*" in *rss=RSS*) echo " RSS EXEC ARGS"; echo "  32 tool emulator -avd Parity_Pixel";; '
              '*) exec /bin/ps "$@";; esac',
    }
    for name, body in commands.items():
        tool = tools / name
        tool.write_text(f"#!/bin/sh\n{body}\n")
        tool.chmod(0o700)
    client.env["PATH"] = str(tools) + os.pathsep + client.env["PATH"]
    client.json("config", "max_devices_ios", "1")
    client.json("status", "--json")
    lease = client.json(*ACQUIRE)
    client.json(*REQUEST, code=4)
    failure = ("request-device", "--kind", "ios", "--name", "Broken Phone", "--profile", "unavailable",
               "--os", "27.0", "--reason", "http failure")
    client.json(*failure, code=4)
    transcript = []
    with client.server() as server:
        for method, path, headers, status, expected in [
            ("GET", "/missing", {}, 404, {"error": "not found"}),
            ("GET", "/api/state", {"Host": "untrusted.invalid"}, 403, {"error": "bad host"}),
            ("POST", "/api/sync", {}, 403, {"error": "forbidden"}),
            ("POST", "/api/sync", {"X-Devlease": "1", "Host": "untrusted.invalid"}, 403,
             {"error": "forbidden"}),
            ("POST", "/api/sync", {"X-Devlease": "1"}, 200, {"status": "ok"}),
            ("POST", "/api/requests/1/reject", {"X-Devlease": "1"}, 200, {"status": "rejected", "request": 1}),
            ("POST", "/api/requests/2/approve", {"X-Devlease": "1"}, 200,
             {"status": "failed", "request": 2, "error": "system image is not installed"}),
            ("POST", "/api/requests/999/reject", {"X-Devlease": "1"}, 400, {"error": "no request 999"}),
            ("POST", "/api/caches/not-a-cache/clean", {"X-Devlease": "1"}, 404, {"error": "unknown cache"}),
            ("POST", "/missing", {"X-Devlease": "1"}, 404, {"error": "not found"}),
        ]:
            body, response_headers = server.request(method, path, headers, status)
            require(body, expected, f"HTTP {method} {path}")
            require(response_headers.get("cache-control"), "no-store", "HTTP cache policy")
            transcript.append((method, path, status, body))
        page, headers = server.request("GET", "/", {}, 200, raw=True)
        if "text/html" not in headers.get("content-type", "") or b"<html" not in page.lower():
            raise AssertionError("dashboard is not HTML")
        body, headers = server.request("GET", "/api/state", {}, 200)
        require((body["memory"]["total"], body["memory"]["used"]), (65536, 49152), "HTTP RAM")
        require(body["device_memory"], {"Parity_Pixel": 32768}, "HTTP per-device RSS")
        require(body["top"], [{"name": "tool", "rss": 32768}], "HTTP top processes")
        if float(headers.get("x-devlease-metrics-at", "0")) <= 0:
            raise AssertionError("missing real metrics sample timestamp")
        registry = {k: body[k] for k in ("devices", "waiters", "requests", "history", "limits")}
        transcript.append(("state", client.canonical(registry)))
        released, _ = server.request("POST", f"/api/leases/{lease['lease']}/release", {"X-Devlease": "1"}, 200)
        require((released["end_reason"], released["cleanup_pending"]), ("released", False), "HTTP release")
        transcript.append(("release", client.canonical(released)))
        for device in registry["devices"]:
            transcript.extend(device_controls(client, server, device))
    return transcript


def device_controls(client, server, device):
    """Compare power, exact app identity, stale generation and confirmed removal on both SDKs."""
    transcript = []
    path = f"/api/devices/{device['id']}/"
    args = ("--kind", device["kind"], "--device", device["native_id"])

    def post(action, code=200, **payload):
        result, _ = server.request("POST", path + action, {"X-Devlease": "1"}, code, payload=payload)
        transcript.append((path + action, code, client.canonical(result)))
        return result

    post("start")
    listed = post("apps")
    require(client.json("apps", "list", *args, "--json"), listed, "CLI and HTTP app inventory")
    transcript.append(("plain list", client.invoke("apps", "list", *args).stdout))
    generation = listed["generation"]
    require(generation, device["last_lease_id"] or 0, "inventory generation")
    target = "com.example.demo"
    post("uninstall", 400, app_id=target, generation=generation)
    post("uninstall", 400, app_id=target, confirm=True, generation=generation - 1)
    post("uninstall", 500, app_id="com.example.protected", confirm=True, generation=generation)
    post("uninstall", app_id=target, confirm=True, generation=generation)
    require([a["id"] for a in post("apps")["apps"]], ["com.example.protected"], "remaining apps")
    post("shutdown")
    post("apps", 400)
    return transcript


def hook_scenario(client):
    """Only submit hook text: never execute the device commands being classified."""
    client.json("status", "--json")
    probe = client.invoke("hook", "probe", code=1)
    if "GUARD_NOT_VERIFIED" not in probe.stderr:
        raise AssertionError("direct hook probe did not explain missing interception")
    transcript = []
    for command, code in [("printf parity", 0), ("git status", 0),
                          ("xcrun simctl boot PARITY-IOS", 2),
                          ("devlease hook probe", 2)]:
        event = json.dumps({"tool_name": "Bash", "tool_input": {"command": command}})
        result = client.invoke("hook", "pretool", code=code, input=event)
        if code and not result.stderr.strip():
            raise AssertionError("denied hook must explain the refusal")
        if not code:
            require((result.stdout, result.stderr), ("", ""), "irrelevant hook output")
        transcript.append((command, code))
    lease = client.json(*ACQUIRE)
    event = json.dumps({"tool_name": "Bash", "tool_input": {"command": "xcrun simctl boot PARITY-IOS"}})
    client.invoke("hook", "pretool", input=event)
    client.json("release", str(lease["lease"]))
    return transcript
