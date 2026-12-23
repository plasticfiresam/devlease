"""Independent black-box contracts for the Go CLI and its local HTTP API."""
import contextlib
import http.client
import json
from pathlib import Path
import sqlite3

import test_devlease


class CLIContracts(test_devlease.Base):
    def result(self, *args, code=0):
        output = self.cli(*args, timeout=5)
        self.assertEqual(output.returncode, code, output.stderr)
        self.assertEqual(output.stderr, "")
        return json.loads(output.stdout)

    def test_invalid_values_and_missing_operands_use_stderr_only(self):
        for args in (
            ("acquire", "--kind", "ios", "--ttl", "0"),
            ("acquire", "--kind", "ios", "--ttl", "nan"),
            ("acquire", "--kind", "ios", "--ttl", "1m", "--wait", "-1"),
            ("requests", "approve"),
            ("release", "999"),
            ("config", "unknown"),
            ("run", "--kind", "ios", "--ttl", "1m"),
        ):
            with self.subTest(args=args):
                output = self.cli(*args, timeout=5)
                self.assertEqual(output.returncode, 2, output.stderr)
                self.assertEqual(output.stdout, "")
                self.assertTrue(output.stderr.strip())

    def test_pending_requests_deduplicate_but_rejection_allows_a_new_decision(self):
        self.result("config", "max_devices_android", "0")
        request = ("request-device", "--kind", "android", "--name", "New Pixel",
                   "--profile", "new-model", "--os", "38", "--reason", "new runtime")
        first = self.result(*request, code=4)["request"]
        self.assertEqual(self.result(*request, code=4), {"status": "pending", "request": first})
        self.assertEqual(self.result("requests", "reject", str(first)),
                         {"status": "rejected", "request": first})
        second = self.result(*request, code=4)["request"]
        self.assertGreater(second, first)
        created = {"status": "created", "request": second, "device": "New Pixel", "id": "New Pixel"}
        self.assertEqual(self.result("requests", "approve", str(second)), created)
        self.assertEqual(self.result("requests", "approve", str(second)),
                         {"status": "created", "request": second, "result": "ok"})
        self.assertEqual(self.log().count("create New Pixel"), 1)
        self.assertEqual([(row["id"], row["status"]) for row in self.result("requests", "list")],
                         [(second, "created"), (first, "rejected")])

    def test_failed_approval_is_terminal_and_automatic_failure_exits_one(self):
        self.result("config", "min_free_gb", "0")
        self.result("config", "max_devices_android", "0")
        request = ("request-device", "--kind", "android", "--name", "Broken Pixel",
                   "--profile", "unavailable", "--os", "99", "--reason", "missing image")
        pending = self.result(*request, code=4)["request"]
        error = "system image is not installed"
        self.assertEqual(self.result("requests", "approve", str(pending)),
                         {"status": "failed", "request": pending, "error": error})
        log = self.log()
        self.assertEqual(self.result("requests", "approve", str(pending)),
                         {"status": "failed", "request": pending, "result": error})
        self.assertEqual(self.log(), log)
        self.result("config", "max_devices_android", "2")
        automatic = self.result(*request, code=1)
        self.assertEqual(automatic["status"], "failed")
        self.assertEqual(automatic["error"], error)
        self.assertGreater(automatic["request"], pending)

    def test_upgrade_preserves_pruned_lease_numbers_without_granting_legacy_ownership(self):
        # A previous Go registry can have a high-water mark above all surviving IDs.
        lease = self.acquire("--device", "UDID-PHONE")
        db = Path(self.env["DEVLEASE_DIR"]) / "devlease.db"
        with contextlib.closing(sqlite3.connect(db)) as con, con:
            con.execute("ALTER TABLE leases DROP COLUMN hook_owner")
            con.execute("PRAGMA user_version=2")
            con.execute("UPDATE sqlite_sequence SET seq=100 WHERE name='leases'")
        event = json.dumps({"tool_name": "Bash", "tool_input": {"command": "xcrun simctl boot UDID-PHONE"}})
        result = self.cli("hook", "pretool", input=event)
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn("LEASE_NOT_OWNED", result.stderr)
        self.result("release", str(lease["lease"]))
        self.assertGreater(self.acquire("--device", "UDID-PHONE")["lease"], 100)
        self.assertEqual(self.cli("hook", "pretool", input=event).returncode, 0)

    def test_successful_boot_renewal_and_cleanup_have_a_complete_ordered_journal(self):
        lease = self.acquire("--device", "UDID-PHONE", "--boot")
        self.result("renew", str(lease["lease"]), "--ttl", "10m")
        self.result("release", str(lease["lease"]))
        record, = self.result("history", "--json")
        self.assertEqual([event["event"] for event in record["events"]],
                         ["acquired", "boot-completed", "renewed", "released", "cleanup-completed"])
        times = [event["at"] for event in record["events"]]
        self.assertEqual(times, sorted(times))
        self.assertLessEqual(record["acquired_at"], record["released_at"])
        self.assertLess(record["released_at"], record["expires_at"])
        counts = self.result("db", "stats")
        self.assertEqual({key: counts[key] for key in ("leases", "lease_events", "lease_runs", "waiters")},
                         {"leases": 1, "lease_events": 5, "lease_runs": 0, "waiters": 0})
        with contextlib.closing(sqlite3.connect(Path(self.env["DEVLEASE_DIR"]) / "devlease.db")) as con:
            self.assertEqual(con.execute("PRAGMA integrity_check").fetchall(), [("ok",)])
            self.assertEqual(con.execute("PRAGMA foreign_key_check").fetchall(), [])
            self.assertEqual(con.execute("PRAGMA journal_mode").fetchone(), ("wal",))


class HTTPContracts(test_devlease.WebFixture):
    def request(self, method, path, headers=None):
        connection = http.client.HTTPConnection("127.0.0.1", self.port, timeout=2)
        try:
            connection.request(method, path, body=b"{}" if method == "POST" else None,
                               headers=headers or {})
            response = connection.getresponse()
            body = response.read()
            self.assertIn("application/json", response.getheader("Content-Type", ""))
            self.assertEqual(response.getheader("Cache-Control"), "no-store")
            return response.status, json.loads(body)
        finally:
            connection.close()

    def test_unknown_routes_foreign_reads_and_missing_requests_have_json_errors(self):
        for method, path, headers, status, message in (
            ("GET", "/missing", {}, 404, "not found"),
            ("GET", "/api/state", {"Host": "untrusted.invalid"}, 403, "bad host"),
            ("POST", "/missing", {"X-Devlease": "1"}, 404, "not found"),
            ("POST", "/api/requests/999/reject", {"X-Devlease": "1"}, 400, "no request 999"),
        ):
            with self.subTest(method=method, path=path):
                self.assertEqual(self.request(method, path, headers), (status, {"error": message}))

    def test_request_rejection_and_creation_failure_are_http_decisions(self):
        output = self.cli("config", "max_devices_android", "0")
        self.assertEqual(output.returncode, 0, output.stderr)
        requests = []
        for name, profile in (("Rejected Pixel", "new-model"), ("Broken Pixel", "unavailable")):
            output = self.cli("request-device", "--kind", "android", "--name", name,
                              "--profile", profile, "--os", "99", "--reason", "HTTP decision")
            self.assertEqual(output.returncode, 4, output.stderr)
            requests.append(json.loads(output.stdout)["request"])
        rejected, failed = requests
        headers = {"X-Devlease": "1"}
        self.assertEqual(self.request("POST", f"/api/requests/{rejected}/reject", headers),
                         (200, {"status": "rejected", "request": rejected}))
        self.assertEqual(self.request("POST", f"/api/requests/{failed}/approve", headers),
                         (200, {"status": "failed", "request": failed,
                                "error": "system image is not installed"}))
        state = json.loads(self.get("/api/state"))
        self.assertEqual([(row["id"], row["status"]) for row in state["requests"]],
                         [(failed, "failed"), (rejected, "rejected")])
