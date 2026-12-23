"""Run the real CLI, hook and web service against a fake device list in a temp directory."""
import contextlib
import errno
import fcntl
import json
import os
import plistlib
import re
import select
import shlex
import signal
import socket
import sqlite3
import subprocess
import sys
import tempfile
import time
import unittest
import urllib.error
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
BINARY = Path(os.environ.get("DEVLEASE_BIN", ROOT / "devlease"))
if not BINARY.is_absolute():
    raise ValueError("DEVLEASE_BIN must be an absolute path")
DEVICES = {"devices": [
    {"kind": "ios", "native_id": "UDID-PHONE", "name": "iPhone 17", "profile": "phone", "os": "27.0"},
    {"kind": "ios", "native_id": "UDID-PAD", "name": "iPad Pro 11-inch (M5)", "profile": "tablet", "os": "27.0"},
    {"kind": "ios", "native_id": "UDID-OLD", "name": "iPhone 17 Old", "profile": "phone", "os": "26.5"},
    {"kind": "android", "native_id": "Pixel_8_API_35", "name": "Pixel_8_API_35", "profile": "phone", "os": "35"},
]}


class Base(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.dir = Path(self.tmp.name)
        (self.dir / "home").mkdir()
        self.fake = self.dir / "fake.json"
        self.fake.write_text(json.dumps(DEVICES))
        self.isolation_bin = self.dir / "isolation-bin"
        self.isolation_bin.mkdir()
        for name in ("xcrun", "adb", "emulator", "avdmanager", "sdkmanager"):
            executable = self.isolation_bin / name
            executable.write_text("#!/bin/sh\nprintf 'host device command forbidden in tests\\n' >&2\nexit 97\n")
            executable.chmod(0o755)
        self.env = {"PATH": str(self.isolation_bin) + os.pathsep + os.defpath,
                    "HOME": str(self.dir / "home"), "TMPDIR": str(self.dir),
                    "XDG_CACHE_HOME": str(self.dir / "home" / ".cache"),
                    "ANDROID_HOME": str(self.dir / "sdk"), "ANDROID_SDK_ROOT": str(self.dir / "sdk"),
                    "ANDROID_AVD_HOME": str(self.dir / "avds"),
                    "DEVLEASE_DIR": str(self.dir / "state"), "DEVLEASE_FAKE_FILE": str(self.fake),
                    "DEVLEASE_HOLDER": "test"}
        if directory := os.getenv("GOCOVERDIR"):
            self.env["GOCOVERDIR"] = directory

    def cli(self, *args, **kw):
        kw.setdefault("cwd", ROOT)
        return subprocess.run([str(BINARY), *args], capture_output=True, text=True, env=self.env, **kw)

    def popen(self, *args):
        return subprocess.Popen([str(BINARY), *args], stdout=subprocess.PIPE,
                                stderr=subprocess.PIPE, text=True, env=self.env, cwd=ROOT)

    def stub(self, name, body, *, python=False):
        executable = self.isolation_bin / name
        executable.write_text(("#!" + sys.executable if python else "#!/bin/sh") + "\n" + body + "\n")
        executable.chmod(0o755)
        return executable

    def operation(self, action, **control):
        data = json.loads(self.fake.read_text())
        data.setdefault("operations", {})[action] = {key: str(value) for key, value in control.items()}
        self.fake.write_text(json.dumps(data))

    def real_backend(self):
        """Keep discovery deterministic while routing all operations to SDK fixtures."""
        self.assertEqual(self.cli("status", "--json").returncode, 0)
        self.env.pop("DEVLEASE_FAKE_FILE", None)
        avds = Path(self.env["ANDROID_AVD_HOME"])
        avds.mkdir(exist_ok=True)
        for device in DEVICES["devices"]:
            if device["kind"] == "android":
                (avds / (device["native_id"] + ".ini")).touch()
        inventory = self.dir / "ios.json"
        inventory.write_text(json.dumps({"devices": {
            "com.apple.CoreSimulator.SimRuntime.iOS-27-0": [
                {"udid": d["native_id"], "name": d["name"], "state": "Shutdown"}
                for d in DEVICES["devices"] if d["kind"] == "ios"]}}))
        self.stub("xcrun", 'if [ "$2" = list ]; then cat ' + shlex.quote(str(inventory)) +
                  '; exit 0; fi\nexit 0')

    def acquire(self, *extra, ttl="5m"):
        out = self.cli("acquire", "--kind", "ios", "--ttl", ttl, *extra)
        self.assertEqual(out.returncode, 0, out.stderr)
        return json.loads(out.stdout)

    def log(self):
        p = self.fake.with_suffix(".log")
        return p.read_text().splitlines() if p.exists() else []


class CommandContracts(Base):
    def test_usage_errors_do_not_open_the_registry(self):
        for args in ((), ("typo",), ("hook", "pretoo"), ("service", "restart"),
                     ("requests",), ("requests", "list", "1"), ("requests", "delete", "1"),
                     ("renew", "0", "--ttl", "5m"), ("acquire", "--kind", "other", "--ttl", "5m"),
                     ("request-device", "--kind", "other"), ("config", "port", "1", "2"),
                     ("status", "extra"), ("db", "stats", "--dry-run")):
            with self.subTest(args=args):
                result = self.cli(*args)
                self.assertEqual(result.returncode, 2, result.stderr)
                self.assertTrue(result.stderr.startswith("devlease: "))
                self.assertEqual(result.stdout, "")
        help_text = self.cli("--help")
        self.assertEqual(help_text.returncode, 0)
        self.assertIn("apps uninstall", help_text.stdout)
        self.assertFalse(Path(self.env["DEVLEASE_DIR"]).exists())

    def test_bad_configuration_is_not_presented_as_defaults_or_used_by_the_service(self):
        self.assertEqual(self.cli("config", "port", "invalid").returncode, 2)
        with contextlib.closing(sqlite3.connect(Path(self.env["DEVLEASE_DIR"]) / "devlease.db")) as con, con:
            con.execute("INSERT OR REPLACE INTO settings VALUES ('port','broken')")
        for args in (("config",), ("config", "port"), ("serve",)):
            with self.subTest(args=args):
                result = self.cli(*args, timeout=3)
                self.assertEqual(result.returncode, 1)
                self.assertIn("REGISTRY_UNAVAILABLE", result.stderr)
                self.assertIn("port", result.stderr)
                self.assertEqual(result.stdout, "")
        self.assertEqual(self.cli("config", "port", "0").returncode, 0)
        self.assertEqual(json.loads(self.cli("config").stdout)["port"], 0)

    def test_registry_path_blocked_before_service_start_or_lease_request(self):
        Path(self.env["DEVLEASE_DIR"]).write_text("not a directory")
        for args in (("serve", "--port", "7777"), ("acquire", "--kind", "ios", "--ttl", "1m")):
            with self.subTest(args=args):
                result = self.cli(*args, timeout=3)
                self.assertEqual(result.returncode, 1)
                self.assertIn("REGISTRY_UNAVAILABLE", result.stderr)
                self.assertEqual(result.stdout, "")

    def test_plain_status_distinguishes_waiting_active_and_pending_cleanup(self):
        lease = self.acquire("--device", "UDID-PHONE", ttl=".25h")
        state = json.loads(self.cli("status", "--json").stdout)
        phone = next(d for d in state["devices"] if d["native_id"] == lease["id"])
        self.assertAlmostEqual(lease["expires_at"] - phone["lease"]["acquired_at"], 900)
        self.assertIn("end=active", self.cli("history").stdout)
        directory = Path(self.env["DEVLEASE_DIR"])
        with contextlib.closing(sqlite3.connect(directory / "devlease.db")) as con, con:
            con.execute("INSERT INTO waiters(kind,profile,os,holder,pid,note,since) "
                        "VALUES('ios','phone','27','next',?,'UI tests',?)", (os.getpid(), time.time()))
        with (directory / f"device-{phone['id']}.lock").open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            release = self.cli("release", str(lease["lease"]))
            self.assertTrue(json.loads(release.stdout)["cleanup_pending"])
            status = self.cli("status")
            self.assertIn("waiting: ios phone 27 - next: UI tests", status.stdout)
            self.assertIn(f"cleanup pending for lease #{lease['lease']}: shutdown in progress", status.stdout)
            self.assertIn(f"devlease release {lease['lease']}", status.stdout)
        self.fake.write_text(json.dumps({**DEVICES, "shutdown_error": "SDK unavailable"}))
        self.cli("release", str(lease["lease"]))
        self.assertIn("SDK unavailable", self.cli("status").stdout)

    def test_rejecting_unknown_request_does_not_add_a_decision(self):
        result = self.cli("requests", "reject", "99")
        self.assertEqual(result.returncode, 2)
        self.assertIn("no request 99", result.stderr)
        self.assertEqual(json.loads(self.cli("requests", "list").stdout), [])


class ServiceCLI(Base):
    def setUp(self):
        super().setUp()
        # Never resolve the host's launchctl, even when testing a missing executable.
        self.env["PATH"] = str(self.isolation_bin)
        self.plist = Path(self.env["HOME"]) / "Library/LaunchAgents/dev.devlease.server.plist"

    def test_install_uses_running_binary_and_registry_port_then_unloads(self):
        self.stub("launchctl", """
echo "$*" >> "$HOME/commands"
if [ "$1" = bootout ]; then exit 3; fi
[ -f "$3" ]
""")
        self.assertEqual(self.cli("config", "port", "8234").returncode, 0)
        result = self.cli("service", "install")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("http://127.0.0.1:8234", result.stdout)
        agent = plistlib.loads(self.plist.read_bytes())
        executable, *args = agent["ProgramArguments"]
        self.assertTrue(BINARY.samefile(executable))
        self.assertEqual(args, ["serve", "--port", "8234"])
        self.assertNotIn("DEVLEASE_FAKE_FILE", agent["EnvironmentVariables"])
        self.assertNotIn("GOCOVERDIR", agent["EnvironmentVariables"])
        self.assertEqual(self.cli("service", "uninstall").returncode, 0)
        self.assertFalse(self.plist.exists())
        commands = (Path(self.env["HOME"]) / "commands").read_text().splitlines()
        domain = f"gui/{os.getuid()}"
        unload = f"bootout {domain}/dev.devlease.server"
        self.assertEqual(commands, [unload, f"bootstrap {domain} {self.plist}", unload])

    def test_install_does_not_claim_success_when_bootstrap_fails_silently(self):
        self.stub("launchctl", "exit 5")
        result = self.cli("service", "install")
        self.assertEqual(result.returncode, 1)
        self.assertIn("launchctl bootstrap failed", result.stderr)
        self.assertNotIn("http://", result.stdout)

    def test_missing_launchctl_preserves_plist_for_recovery(self):
        for action in ("install", "uninstall"):
            with self.subTest(action=action):
                result = self.cli("service", action)
                self.assertEqual(result.returncode, 1)
                self.assertIn("launchctl", result.stderr)
                self.assertTrue(self.plist.is_file())

    def test_unwritable_agent_path_does_not_unload_working_service(self):
        self.stub("launchctl", ': > "$HOME/called"')
        self.plist.parent.mkdir(parents=True)
        self.plist.mkdir()
        result = self.cli("service", "install")
        self.assertEqual(result.returncode, 1)
        self.assertIn(self.plist.name, result.stderr)
        self.assertFalse((Path(self.env["HOME"]) / "called").exists())


class DeviceControls(Base):
    def test_apps_require_a_running_device_and_exact_native_id(self):
        out = self.cli("apps", "list", "--kind", "ios", "--device", "UDID-PHONE", "--json")
        self.assertEqual(out.returncode, 2, out.stderr)
        self.assertIn("running", out.stderr)
        out = self.cli("apps", "list", "--kind", "ios", "--device", "iPhone", "--json")
        self.assertEqual(out.returncode, 2)
        self.assertIn("native ID", out.stderr)

    def fixture_apps(self):
        apps = [{"id": "com.example.demo", "name": "Demo", "type": "user"},
                {"id": "com.example.system", "name": "Settings", "type": "system"},
                {"id": "com.example.unknown"}]
        data = {"devices": [dict(d, booted=True, running_port=5554 if d["kind"] == "android" else None)
                            for d in DEVICES["devices"]],
                "apps": {d["native_id"]: apps for d in DEVICES["devices"]}}
        self.fake.write_text(json.dumps(data))
        return data

    def test_cli_lists_and_uninstalls_only_confirmed_user_apps_for_both_platforms(self):
        self.fixture_apps()
        for kind, native_id in (("ios", "UDID-PHONE"), ("android", "Pixel_8_API_35")):
            with self.subTest(kind=kind):
                args = ("--kind", kind, "--device", native_id)
                listed = self.cli("apps", "list", *args, "--json")
                self.assertEqual(listed.returncode, 0, listed.stderr)
                result = json.loads(listed.stdout)
                self.assertEqual(result["native_id"], native_id)
                self.assertEqual(result["apps"][0], {"id": "com.example.demo", "name": "Demo", "type": "user",
                                                     "removable": True})
                self.assertFalse(any(app["removable"] for app in result["apps"][1:]))
                self.assertNotEqual(self.cli("apps", "uninstall", *args, "com.example.demo").returncode, 0)
                for target in ("com.example.system", "com.example.unknown", "com.example.missing", "--wipe", "com.x;reboot"):
                    refused = self.cli("apps", "uninstall", *args, target, "--yes")
                    self.assertNotEqual(refused.returncode, 0)
                removed = self.cli("apps", "uninstall", *args, "com.example.demo", "--yes")
                self.assertEqual(removed.returncode, 0, removed.stderr)
                remaining = json.loads(self.cli("apps", "list", *args, "--json").stdout)["apps"]
                self.assertEqual([app["id"] for app in remaining], ["com.example.system", "com.example.unknown"])

    def test_cli_refuses_leases_cleanup_and_surfaces_backend_failure(self):
        data = self.fixture_apps()
        lease = self.acquire("--device", "UDID-PHONE")
        args = ("--kind", "ios", "--device", "UDID-PHONE")
        # A copied lease environment or matching holder label is not ownership.
        self.env["DEVLEASE_LEASE"] = str(lease["lease"])
        out = self.cli("apps", "list", *args, "--json")
        self.assertEqual(out.returncode, 2)
        self.assertIn("leased", out.stderr)
        state = json.loads(self.cli("status", "--json").stdout)
        device_id = next(d["id"] for d in state["devices"] if d["native_id"] == "UDID-PHONE")
        with (Path(self.env["DEVLEASE_DIR"]) / f"device-{device_id}.lock").open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            release = self.cli("release", str(lease["lease"]))
            self.assertTrue(json.loads(release.stdout)["cleanup_pending"])
        self.assertIn("cleanup", self.cli("apps", "list", *args, "--json").stderr)
        other = ("--kind", "ios", "--device", "UDID-PAD")
        data["apps_error"] = "inventory failed"
        self.fake.write_text(json.dumps(data))
        out = self.cli("apps", "list", *other, "--json")
        self.assertEqual(out.returncode, 1)
        self.assertIn("inventory failed", out.stderr)

    def test_app_checks_publish_power_even_when_removal_is_refused_or_device_stopped(self):
        self.fixture_apps()
        args = ("--kind", "ios", "--device", "UDID-PHONE")
        def power():
            devices = json.loads(self.cli("status", "--json").stdout)["devices"]
            return next(d["runtime"]["state"] for d in devices if d["native_id"] == "UDID-PHONE")
        self.assertEqual(self.cli("apps", "list", *args).returncode, 0)
        self.assertEqual(power(), "running")
        self.assertEqual(self.cli("apps", "uninstall", *args, "com.example.system", "--yes").returncode, 1)
        self.assertEqual(power(), "running")
        self.fake.write_text(json.dumps(DEVICES))
        self.assertEqual(self.cli("apps", "list", *args).returncode, 2)
        self.assertEqual(power(), "off")

    def test_short_lease_changes_inventory_generation_only_for_its_device(self):
        def generations():
            devices = json.loads(self.cli("status", "--json").stdout)["devices"]
            return {d["native_id"]: d["last_lease_id"] for d in devices}
        before = generations()
        lease = self.acquire("--device", "UDID-PHONE")
        self.assertEqual(self.cli("release", str(lease["lease"]), "--keep-booted").returncode, 0)
        self.assertEqual(generations(), {**before, "UDID-PHONE": lease["lease"]})

    def test_acquisition_during_discovery_prevents_the_app_command(self):
        self.real_backend()
        self.env["TEST_BINARY"] = str(BINARY)
        self.stub("xcrun", """
import json, os, subprocess, sys
from pathlib import Path
assert sys.argv[1:3] == ["simctl", "list"], sys.argv
lease = subprocess.check_output([os.environ["TEST_BINARY"], "acquire", "--kind", "ios",
                                 "--device", "UDID-PHONE", "--ttl", "5m"], timeout=3)
Path(os.environ["TMPDIR"], "winner.json").write_bytes(lease)
print(json.dumps({"devices": {"com.apple.CoreSimulator.SimRuntime.iOS-27-0": [
    {"udid": "UDID-PHONE", "name": "Phone", "state": "Booted"}]}}))
""", python=True)
        result = self.cli("apps", "list", "--kind", "ios", "--device", "UDID-PHONE", timeout=5)
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn("leased", result.stderr)
        winner = json.loads((self.dir / "winner.json").read_text())
        devices = json.loads(self.cli("status", "--json").stdout)["devices"]
        phone = next(d for d in devices if d["native_id"] == "UDID-PHONE")
        self.assertEqual(phone["lease"]["id"], winner["lease"])

    def test_first_state_read_on_a_new_registry_does_not_compete_with_a_writer(self):
        self.fake.write_text('{"devices":[]}')
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        server = self.popen("serve", "--port", str(port))
        self.addCleanup(Lifecycle.stop_process, self, server)
        self.assertTrue(select.select([server.stdout], [], [], 5)[0])
        self.assertIn(f"http://127.0.0.1:{port}", server.stdout.readline())
        db = Path(self.env["DEVLEASE_DIR"]) / "devlease.db"
        with contextlib.closing(sqlite3.connect(db)) as writer:
            writer.execute("BEGIN IMMEDIATE")
            with urllib.request.urlopen(f"http://127.0.0.1:{port}/api/state", timeout=3) as response:
                state = json.load(response)
            self.assertEqual((state["devices"], state["waiters"]), ([], []))


class Leasing(Base):
    def test_ttl_above_the_cap_is_refused(self):
        out = self.cli("acquire", "--kind", "ios", "--ttl", "31m")
        self.assertEqual(out.returncode, 2)
        self.assertIn("1800s", out.stderr)

    def test_ttl_is_required(self):
        self.assertNotEqual(self.cli("acquire", "--kind", "ios").returncode, 0)

    def test_profile_and_os_pick_the_matching_device(self):
        self.assertEqual(self.acquire("--profile", "tablet")["id"], "UDID-PAD")
        self.assertEqual(self.acquire("--os", "26.5")["id"], "UDID-OLD")

    def test_nothing_matches_exits_3_and_points_to_request_device(self):
        out = self.cli("acquire", "--kind", "ios", "--ttl", "5m", "--os", "99")
        self.assertEqual(out.returncode, 3)
        self.assertIn("request-device", out.stderr)

    def test_second_agent_waits_for_the_only_matching_device_then_gets_it(self):
        first = self.acquire("--profile", "tablet")
        waiter = self.popen("acquire", "--kind", "ios", "--ttl", "5m", "--profile", "tablet", "--wait", "30s")
        time.sleep(2)
        self.assertIsNone(waiter.poll(), "must still be waiting")
        self.assertEqual(json.loads(self.cli("status", "--json").stdout)["waiters"][0]["kind"], "ios")
        self.cli("release", str(first["lease"]))
        out, err = waiter.communicate(timeout=15)
        self.assertEqual(waiter.returncode, 0, err)
        self.assertEqual(json.loads(out)["id"], "UDID-PAD")
        self.assertIn("held by test", err)

    def test_wait_timeout_exits_75(self):
        self.acquire("--profile", "tablet")
        out = self.cli("acquire", "--kind", "ios", "--ttl", "5m", "--profile", "tablet", "--wait", "2s")
        self.assertEqual(out.returncode, 75)

    def test_limit_of_simultaneous_devices_is_enforced(self):
        self.acquire("--profile", "tablet")
        self.acquire("--os", "26.5")
        out = self.cli("acquire", "--kind", "ios", "--ttl", "5m", "--wait", "2s")
        self.assertEqual(out.returncode, 75, "limit_ios is 2, the third must wait although a phone is free")

    def test_earlier_waiter_keeps_its_place(self):
        a = self.acquire("--profile", "tablet")
        self.acquire("--os", "26.5")
        w1 = self.popen("acquire", "--kind", "ios", "--ttl", "5m", "--profile", "tablet", "--wait", "30s")
        time.sleep(1.5)
        w2 = self.popen("acquire", "--kind", "ios", "--ttl", "5m", "--profile", "tablet", "--wait", "30s")
        time.sleep(1.5)
        self.cli("release", str(a["lease"]))
        out1, _ = w1.communicate(timeout=15)
        self.assertEqual(w1.returncode, 0)
        self.assertEqual(json.loads(out1)["id"], "UDID-PAD")
        self.assertIsNone(w2.poll(), "the later waiter keeps waiting")
        w2.kill()
        w2.communicate()

    def test_expired_lease_is_taken_over_and_the_device_shut_down(self):
        self.acquire("--profile", "tablet", ttl="1s")
        time.sleep(2)
        self.assertEqual(self.acquire("--profile", "tablet")["id"], "UDID-PAD")
        self.assertIn("shutdown UDID-PAD", self.log())

    def test_dead_holder_pid_frees_the_device(self):
        dead = subprocess.Popen(["true"])
        dead.wait()
        self.acquire("--profile", "tablet", "--pid", str(dead.pid))
        self.assertEqual(self.acquire("--profile", "tablet")["id"], "UDID-PAD")

    def test_renew_extends_but_not_past_the_cap(self):
        lease = self.acquire("--profile", "tablet")
        out = self.cli("renew", str(lease["lease"]), "--ttl", "20m")
        self.assertGreater(json.loads(out.stdout)["expires_at"], lease["expires_at"] + 600)
        self.assertEqual(self.cli("renew", str(lease["lease"]), "--ttl", "40m").returncode, 2)

    def test_renew_of_a_released_lease_fails(self):
        lease = self.acquire("--profile", "tablet")
        self.cli("release", str(lease["lease"]))
        self.assertEqual(self.cli("renew", str(lease["lease"]), "--ttl", "5m").returncode, 2)

    def test_boot_and_release_shutdown(self):
        lease = self.acquire("--profile", "tablet", "--boot")
        self.assertIn("boot UDID-PAD", self.log())
        self.cli("release", str(lease["lease"]))
        self.assertIn("shutdown UDID-PAD", self.log())

    def test_android_recycles_only_idle_ports_and_preserves_returning_devices(self):
        first = json.loads(self.cli("acquire", "--kind", "android", "--ttl", "5m").stdout)
        original = DEVICES["devices"][-1]
        def scan(names, busy=()):
            devices = [dict(original, name=name, native_id=name) for name in names]
            self.fake.write_text(json.dumps({"devices": devices, "busy_ports": busy}))
            with contextlib.closing(sqlite3.connect(Path(self.env["DEVLEASE_DIR"]) / "devlease.db")) as con:
                con.execute("DELETE FROM settings WHERE key='synced_android'")
                con.commit()
            state = json.loads(self.cli("status", "--json").stdout)
            return {d["name"]: d["port"] for d in state["devices"] if d["kind"] == "android"}

        self.assertEqual(scan(["B"]), {"B": 5556})
        self.assertEqual(self.cli("release", str(first["lease"])).returncode, 0)
        self.assertEqual(scan(["B", "C"], [5554]), {"B": 5556, "C": 5558})
        self.assertEqual(scan(["B", "C"]), {"B": 5556, "C": 5558})
        self.assertEqual(scan(["B", "C", "D"], [5554])["D"], 5560)
        self.assertEqual(scan(["B", "C", "D", "E"])["E"], 5554)
        ports = scan(["B", "C", "D", "E", original["name"]])
        self.assertEqual(ports[original["name"]], 5562)
        repeat = json.loads(self.cli("release", str(first["lease"])).stdout)
        self.assertEqual(repeat["serial"], first["serial"])
        self.assertEqual(json.loads(self.cli("history", "--json").stdout)[0]["native_id"], first["id"])

    def test_missing_avd_does_not_release_offline_or_unconfirmed_serial(self):
        self.cli("status", "--json")
        del self.env["DEVLEASE_FAKE_FILE"]
        avds = Path(self.env["ANDROID_AVD_HOME"])
        avds.mkdir()
        adb = Path(self.env["ANDROID_HOME"]) / "platform-tools" / "adb"
        adb.parent.mkdir(parents=True)
        adb.write_text("""#!/bin/sh
[ -n "$LIST" ] || exit 1
echo 'List of devices attached'
echo "$LIST"
""")
        adb.chmod(0o755)
        for listing in ("", "emulator-5554 offline"):
            self.env["LIST"] = listing
            with contextlib.closing(sqlite3.connect(Path(self.env["DEVLEASE_DIR"]) / "devlease.db")) as con:
                con.execute("DELETE FROM settings WHERE key='synced_android'")
                con.commit()
                self.assertEqual(self.cli("status", "--json").returncode, 0)
                row = con.execute("SELECT present,port FROM devices WHERE kind='android'").fetchone()
                self.assertEqual(row, (0, 5554))

    def test_no_boot_run_refuses_a_foreign_avd_before_invoking_the_client(self):
        self.cli("status", "--json")
        self.fake.write_text(json.dumps({**DEVICES, "busy_ports": [5554]}))
        marker = self.dir / "client-started"
        result = self.cli("run", "--kind", "android", "--ttl", "5m", "--", sys.executable,
                          "-c", f"from pathlib import Path; Path({str(marker)!r}).touch()")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertFalse(marker.exists())
        self.assertEqual(self.log(), [])
        state = json.loads(self.cli("status", "--json").stdout)
        self.assertTrue(all(d["lease"] is None for d in state["devices"]))

    def test_interrupted_android_verification_releases_the_reservation_without_shutdown(self):
        started, resume = self.dir / "verify-started", self.dir / "verify-resume"
        self.operation("verify_assignment", started_file=started, resume_file=resume)
        process = self.popen("acquire", "--kind", "android", "--ttl", "5m")
        self.addCleanup(Lifecycle.stop_process, self, process)
        Lifecycle.wait_file(self, started, process)
        process.send_signal(signal.SIGINT)
        _, err = process.communicate(timeout=3)
        self.assertEqual(process.returncode, 130, err)
        self.assertEqual(self.log(), [])
        self.operation("verify_assignment")
        lease = self.cli("acquire", "--kind", "android", "--ttl", "5m", "--wait", "0s")
        self.assertEqual(lease.returncode, 0, lease.stderr)
        self.assertEqual(self.log(), [])

    def test_known_avd_remains_available_when_another_has_no_free_port(self):
        self.cli("status", "--json")
        extra = {**DEVICES["devices"][-1], "native_id": "New", "name": "New"}
        self.fake.write_text(json.dumps({"devices": [*DEVICES["devices"], extra],
                                         "busy_ports": list(range(5556, 5700, 2))}))
        with contextlib.closing(sqlite3.connect(Path(self.env["DEVLEASE_DIR"]) / "devlease.db")) as con:
            con.execute("DELETE FROM settings WHERE key='synced_android'")
            con.commit()
        lease = self.cli("acquire", "--kind", "android", "--device", "Pixel_8_API_35", "--ttl", "5m")
        self.assertEqual(lease.returncode, 0, lease.stderr)
        self.assertEqual(json.loads(lease.stdout)["serial"], "emulator-5554")

    def test_android_lease_reports_the_emulator_serial(self):
        out = self.cli("acquire", "--kind", "android", "--ttl", "5m")
        self.assertEqual(json.loads(out.stdout)["serial"], "emulator-5554")

    def test_text_status_identifies_the_lease_and_time_left(self):
        lease = self.acquire("--profile", "tablet", "--note", "screenshots", ttl="15m")
        status = self.cli("status")
        self.assertRegex(status.stdout, rf"iPad.*lease #{lease['lease']}\b.*held by test.*\d+m \d+s.*screenshots")
        devices = json.loads(self.cli("status", "--json").stdout)["devices"]
        self.assertTrue(any(d["lease"] and d["lease"]["id"] == lease["lease"] for d in devices))

    def test_run_exports_the_device_and_releases_after_the_command(self):
        out = self.cli("run", "--kind", "ios", "--ttl", "5m", "--profile", "tablet", "--",
                       sys.executable, "-c", "import os,sys;print(os.environ['DEVLEASE_DEVICE']);sys.exit(7)")
        self.assertEqual(out.returncode, 7)
        self.assertEqual(out.stdout.strip(), "UDID-PAD")
        states = json.loads(self.cli("status", "--json").stdout)["devices"]
        self.assertTrue(all(d["lease"] is None for d in states))

    def test_run_stops_the_command_when_the_lease_runs_out(self):
        out = self.cli("run", "--kind", "ios", "--ttl", "2s", "--profile", "tablet", "--",
                       sys.executable, "-c", "import time;time.sleep(60)")
        self.assertEqual(out.returncode, 124)
        self.assertIn("ran out", out.stderr)

    def test_run_preserves_child_75_and_124_without_registry_timeout_diagnostics(self):
        for code in (75, 124):
            with self.subTest(code=code):
                out = self.cli("run", "--kind", "ios", "--ttl", "5m", "--",
                               sys.executable, "-c", f"raise SystemExit({code})")
                self.assertEqual(out.returncode, code)
                self.assertEqual(out.stderr, "")
                states = json.loads(self.cli("status", "--json").stdout)["devices"]
                self.assertTrue(all(d["lease"] is None for d in states))

    def test_run_wait_timeout_does_not_start_the_child(self):
        self.acquire("--profile", "tablet")
        out = self.cli("run", "--kind", "ios", "--profile", "tablet", "--ttl", "5m",
                       "--wait", "0s", "--", sys.executable, "-c", "print('child started')")
        self.assertEqual(out.returncode, 75)
        self.assertIn("devlease: no ios device became free in 0s", out.stderr)
        self.assertEqual(out.stdout, "")

    def test_killed_waiter_does_not_hold_up_the_queue(self):
        a = self.acquire("--profile", "tablet")
        w = self.popen("acquire", "--kind", "ios", "--ttl", "5m", "--profile", "tablet", "--wait", "60s")
        time.sleep(1.5)
        w.kill()
        w.communicate()
        self.cli("release", str(a["lease"]))
        self.assertEqual(self.acquire("--profile", "tablet")["id"], "UDID-PAD")


class Lifecycle(Base):
    def rows(self, table="leases"):
        with contextlib.closing(sqlite3.connect(Path(self.env["DEVLEASE_DIR"]) / "devlease.db")) as con:
            con.row_factory = sqlite3.Row
            return [dict(row) for row in con.execute(f"SELECT * FROM {table} ORDER BY id")]

    def wait_file(self, path, process=None, timeout=5):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if path.exists():
                return
            if process and process.poll() is not None:
                self.fail(f"process exited before {path.name}: {process.communicate()}")
            time.sleep(.02)
        self.fail(f"timed out waiting for {path.name}")

    def stop_process(self, process):
        if process.poll() is None:
            process.kill()
        process.communicate(timeout=5)

    def delayed_cleaner(self, *args):
        started, resume = self.dir / "shutdown-started", self.dir / "shutdown-resume"
        self.operation("shutdown", started_file=started, resume_file=resume)
        process = self.popen(*args)
        self.addCleanup(self.stop_process, process)
        self.addCleanup(resume.touch)
        self.wait_file(started, process)
        return process, resume

    def check_cleanup_race(self, reaping):
        first = self.acquire("--device", "UDID-PAD", "--boot", ttl=".3s" if reaping else "5m")
        if reaping:
            time.sleep(.4)
            cleaner, resume = self.delayed_cleaner("status", "--json")
        else:
            cleaner, resume = self.delayed_cleaner("release", str(first["lease"]))
        out = self.cli("acquire", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m",
                       "--boot", "--wait", "1s", timeout=4)
        self.assertEqual(out.returncode, 75, (out.stdout, out.stderr, self.log()))
        self.assertEqual(self.log(), ["boot UDID-PAD"])
        # A slow shutdown of this device must not lock the registry or other devices.
        event = json.dumps({"tool_name": "Bash", "tool_input": {"command": "git status"}})
        self.assertEqual(self.cli("hook", "pretool", input=event, timeout=1).returncode, 0)
        other = self.cli("acquire", "--kind", "ios", "--device", "UDID-PHONE", "--ttl", "5m",
                         "--wait", "0s", timeout=2)
        self.assertEqual(other.returncode, 0, other.stderr)
        resume.touch()
        _, err = cleaner.communicate(timeout=5)
        self.assertEqual(cleaner.returncode, 0, err)
        self.acquire("--device", "UDID-PAD", "--boot", "--wait", "1s")
        self.assertEqual(self.log(), ["boot UDID-PAD", "shutdown UDID-PAD", "boot UDID-PAD"])

    def test_release_reserves_the_device_until_shutdown_completes(self):
        self.check_cleanup_race(False)

    def test_reap_reserves_the_device_until_shutdown_completes(self):
        self.check_cleanup_race(True)

    def test_nested_run_reuses_the_verified_parent_without_renew_or_release(self):
        nested = [str(BINARY), "run", "--kind", "ios", "--profile", "tablet",
                  "--os", "27", "--device", "UDID-PAD", "--ttl", "30m", "--boot", "--wait", "0s", "--",
                  sys.executable, "-c", "import os;print(os.environ['DEVLEASE_LEASE'])"]
        code = (
            "import json,os,sqlite3,subprocess;"
            "con=sqlite3.connect(os.path.join(os.environ['DEVLEASE_DIR'],'devlease.db'));"
            "before=con.execute('SELECT id,expires_at,released_at FROM leases').fetchall();"
            f"out=subprocess.run({nested!r},capture_output=True,text=True,timeout=5);"
            "after=con.execute('SELECT id,expires_at,released_at FROM leases').fetchall();"
            "print(json.dumps({'code':out.returncode,'out':out.stdout,'err':out.stderr,"
            "'before':before,'after':after,'parent':os.environ['DEVLEASE_LEASE']}))"
        )
        out = self.cli("run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--boot", "--",
                       sys.executable, "-c", code, timeout=8)
        self.assertEqual(out.returncode, 0, out.stderr)
        data = json.loads(out.stdout)
        self.assertEqual(data["code"], 0, data)
        self.assertEqual(data["out"].strip(), data["parent"])
        self.assertEqual(data["before"], data["after"])
        self.assertEqual(len(self.rows()), 1)
        self.assertEqual(self.rows("waiters"), [])
        self.assertEqual(self.log(), ["boot UDID-PAD", "shutdown UDID-PAD"])

    def test_inherited_manual_id_is_refused_without_queue_or_side_effects(self):
        lease = self.acquire("--device", "UDID-PAD", "--boot")
        before = self.rows()
        self.env.update(DEVLEASE_LEASE=str(lease["lease"]), DEVLEASE_DEVICE=lease["id"],
                        DEVLEASE_SERIAL=lease["serial"])
        out = self.cli("run", "--kind", "ios", "--device", "UDID-PHONE", "--ttl", "5m", "--wait", "0s",
                       "--boot", "--", sys.executable, "-c", "print('started')", timeout=3)
        self.assertEqual(out.returncode, 2, out.stderr)
        self.assertIn("INHERITED_LEASE_REFUSED", out.stderr)
        self.assertIn("Next:", out.stderr)
        self.assertEqual(out.stdout, "")
        self.assertEqual(self.rows(), before)
        self.assertEqual(self.rows("waiters"), [])
        self.assertEqual(self.log(), ["boot UDID-PAD"])

    def test_killing_run_does_not_leave_its_command_running(self):
        ready = self.dir / "command-pid"
        code = f"import os,time;from pathlib import Path;Path({str(ready)!r}).write_text(str(os.getpid()));time.sleep(60)"
        run = self.popen("run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--",
                         sys.executable, "-c", code)
        self.addCleanup(self.stop_process, run)
        self.wait_file(ready, run)
        pid = int(ready.read_text())
        def cleanup_child():
            try:
                os.kill(pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
        self.addCleanup(cleanup_child)
        run.kill()
        # A leaked command also keeps the CLI stdout pipe open.
        run.communicate(timeout=5)
        deadline = time.monotonic() + 3
        while time.monotonic() < deadline:
            try:
                os.kill(pid, 0)
            except ProcessLookupError:
                break
            time.sleep(.02)
        else:
            self.fail("the command survived its run owner")
        self.acquire("--device", "UDID-PAD", "--wait", "1s")
        self.assertEqual(self.rows()[0]["end_reason"], "holder-dead")

    def test_service_reaps_expired_leases_without_http_requests(self):
        self.assertEqual(self.cli("config", "port", "0").returncode, 0)
        self.acquire("--device", "UDID-PAD", ttl=".1s")
        service = self.popen("serve", "--port", "0")
        self.addCleanup(self.stop_process, service)
        self.wait_file(self.fake.with_suffix(".log"), service, timeout=6)
        self.assertEqual(self.log(), ["shutdown UDID-PAD"])
        self.assertEqual(self.rows()[0]["end_reason"], "expired")

    def test_cleanup_backoff_is_shared_across_cli_processes_and_increases_after_failure(self):
        lease = self.acquire("--device", "UDID-PAD")
        self.operation("shutdown", error="unavailable")
        self.assertEqual(self.cli("release", str(lease["lease"])).returncode, 1)
        retry = self.rows()[0]["cleanup_retry_at"]
        self.assertAlmostEqual(retry - time.time(), 5, delta=1)
        due, failures = 5, 1
        for offset, attempted in ((1, False), (5, True), (11, False), (15, True), (35, True),
                                  (75, True), (155, True), (315, True), (614, False), (615, True)):
            # Move only the stored retry deadline, keeping the real CLI and clock.
            with contextlib.closing(sqlite3.connect(Path(self.env["DEVLEASE_DIR"]) / "devlease.db")) as con:
                con.execute("UPDATE leases SET cleanup_retry_at=? WHERE id=?",
                            (time.time() + due - offset - .01, lease["lease"]))
                con.commit()
            status = self.cli("status", "--json")
            self.assertEqual(status.returncode, 0, status.stderr)
            self.assertEqual("CLEANUP_PENDING" in status.stderr, attempted, offset)
            pad = next(d for d in json.loads(status.stdout)["devices"] if d["native_id"] == "UDID-PAD")
            self.assertTrue(pad["lease"]["cleanup_pending"])
            if attempted:
                failures += 1
                delay = min(5 * 2 ** (failures - 1), 300)
                due = offset + delay
                self.assertAlmostEqual(self.rows()[0]["cleanup_retry_at"] - time.time(), delay, delta=1)
            self.assertEqual(self.rows()[0]["cleanup_failures"], failures)
        self.operation("shutdown")
        self.assertEqual(self.cli("release", str(lease["lease"])).returncode, 0)
        self.assertEqual(self.log(), ["shutdown UDID-PAD"])
        sources = [r["source"] for r in self.rows("lease_events") if r["event"].startswith("cleanup-")]
        self.assertEqual(sources, ["release"] + ["status"] * 7 + ["release"])

    def test_run_finalizer_does_not_repeat_a_failed_concurrent_release(self):
        ready = self.dir / "finalizer-ready"
        owner = self.popen("run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--",
                           sys.executable, "-c", "import time;from pathlib import Path;"
                           f"Path({str(ready)!r}).touch();time.sleep(60)")
        self.addCleanup(self.stop_process, owner)
        self.wait_file(ready, owner)
        lease = self.rows()[0]["id"]
        self.operation("shutdown", error="shutdown failed")
        result = self.cli("release", str(lease), timeout=3)
        _, err = owner.communicate(timeout=4)
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertEqual((result.stderr + err).count("CLEANUP_PENDING"), 1)
        self.assertTrue(self.rows()[0]["cleanup_pending"])
        self.assertEqual([r["event"] for r in self.rows("lease_events")].count("cleanup-failed"), 1)
        self.operation("shutdown")
        self.assertEqual(self.cli("release", str(lease)).returncode, 0)

    def test_failed_cleanup_is_visible_and_retry_does_not_shutdown_a_new_lease(self):
        first = self.acquire("--device", "UDID-PAD", "--boot")
        self.operation("shutdown", error="fake shutdown unavailable")
        failed = self.cli("release", str(first["lease"]), timeout=3)
        self.assertEqual(failed.returncode, 1, failed.stderr)
        self.assertIn("CLEANUP_PENDING", failed.stderr)
        self.assertIn(f"devlease release {first['lease']}", failed.stderr)
        self.assertTrue(json.loads(failed.stdout)["cleanup_pending"])
        # Another process must respect the previous failure's backoff and its own --wait.
        waiting = self.cli("acquire", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m",
                           "--wait", ".2s", "--boot", timeout=3)
        self.assertEqual(waiting.returncode, 75, waiting.stderr)
        self.assertNotIn("fake shutdown unavailable", waiting.stderr)
        self.assertEqual([r["event"] for r in self.rows("lease_events")].count("cleanup-failed"), 1)
        self.assertEqual(self.rows("waiters"), [])
        self.operation("shutdown")
        fixed = self.cli("release", str(first["lease"]), timeout=3)
        self.assertEqual(fixed.returncode, 0, fixed.stderr)
        self.assertFalse(json.loads(fixed.stdout)["cleanup_pending"])
        self.acquire("--device", "UDID-PAD", "--boot")
        self.cli("release", str(first["lease"]))
        self.assertEqual(self.log(), ["boot UDID-PAD", "shutdown UDID-PAD", "boot UDID-PAD"])

    def test_same_attempt_reap_cleans_before_boot_and_keep_booted_never_retries(self):
        old = self.acquire("--device", "UDID-PAD", "--boot", ttl=".1s")
        time.sleep(.15)
        current = self.acquire("--device", "UDID-PAD", "--boot", "--wait", "1s")
        self.assertEqual(self.log(), ["boot UDID-PAD", "shutdown UDID-PAD", "boot UDID-PAD"])
        kept = self.cli("release", str(current["lease"]), "--keep-booted")
        self.assertEqual(kept.returncode, 0, kept.stderr)
        next_lease = self.acquire("--device", "UDID-PAD", "--boot")
        for lease in (old, current):
            self.cli("release", str(lease["lease"]))
        self.assertEqual(self.log(), ["boot UDID-PAD", "shutdown UDID-PAD", "boot UDID-PAD", "boot UDID-PAD"])
        self.assertIsNone(self.rows()[-1]["released_at"])
        self.assertEqual(next_lease["id"], "UDID-PAD")

    def test_same_attempt_does_not_issue_a_new_lease_before_its_cleanup(self):
        self.acquire("--device", "UDID-PAD", "--boot", ttl=".1s")
        time.sleep(.15)
        cleaner, resume = self.delayed_cleaner("acquire", "--kind", "ios", "--device", "UDID-PAD",
                                               "--ttl", "5m", "--boot", "--wait", "5s")
        self.assertTrue(all(row["released_at"] is not None for row in self.rows()))
        out = self.cli("acquire", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--boot",
                       "--wait", ".2s", timeout=2)
        self.assertEqual(out.returncode, 75, out.stderr)
        resume.touch()
        stdout, stderr = cleaner.communicate(timeout=3)
        self.assertEqual(cleaner.returncode, 0, stderr)
        self.assertEqual(json.loads(stdout)["id"], "UDID-PAD")
        self.assertEqual(self.log(), ["boot UDID-PAD", "shutdown UDID-PAD", "boot UDID-PAD"])

    def test_nested_request_timeout_leaves_the_parent_active(self):
        nested = [str(BINARY), "run", "--kind", "ios", "--device", "UDID-PAD",
                  "--ttl", ".3s", "--wait", "0s", "--", sys.executable, "-c", "import time;time.sleep(60)"]
        code = ("import json,os,sqlite3,subprocess;"
                f"out=subprocess.run({nested!r},capture_output=True,text=True,timeout=4);"
                "con=sqlite3.connect(os.path.join(os.environ['DEVLEASE_DIR'],'devlease.db'));"
                "print(json.dumps({'code':out.returncode,'err':out.stderr,"
                "'rows':con.execute('SELECT released_at FROM leases').fetchall()}))")
        out = self.cli("run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--",
                       sys.executable, "-c", code, timeout=6)
        self.assertEqual(out.returncode, 0, out.stderr)
        data = json.loads(out.stdout)
        self.assertEqual(data["code"], 124, data)
        self.assertIn("ran out", data["err"])
        self.assertEqual(data["rows"], [[None]])
        self.assertEqual(len(self.rows()), 1)
        self.assertEqual(self.log(), ["shutdown UDID-PAD"])

    def test_nested_long_request_cannot_outlive_the_parent_remaining_budget(self):
        ready = self.dir / "nested-command-pid"
        child = ("import os,time;from pathlib import Path;"
                 f"Path({str(ready)!r}).write_text(str(os.getpid()));time.sleep(60)")
        nested = [str(BINARY), "run", "--kind", "ios", "--device", "UDID-PAD",
                  "--ttl", "20m", "--wait", "0s", "--", sys.executable, "-c", child]
        out = self.cli("run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "1s", "--",
                       *nested, timeout=4)
        self.assertEqual(out.returncode, 124, out.stderr)
        self.assertTrue(ready.exists(), out.stderr)
        pid = int(ready.read_text())
        deadline = time.monotonic() + 2
        while time.monotonic() < deadline:
            state = subprocess.run(["ps", "-p", str(pid), "-o", "stat="], capture_output=True, text=True)
            if not state.stdout.strip() or state.stdout.strip().startswith("Z"):
                break
            time.sleep(.02)
        else:
            os.kill(pid, signal.SIGKILL)
            self.fail("nested command outlived its parent's budget")
        self.assertEqual(len(self.rows()), 1)
        self.assertIsNotNone(self.rows()[0]["released_at"])
        self.assertEqual(self.log(), ["shutdown UDID-PAD"])

    def test_stale_malformed_or_incompatible_inheritance_never_acquires(self):
        lease = self.acquire("--device", "UDID-PAD", "--boot", ttl=".1s")
        time.sleep(.15)
        before = self.rows()
        for value in (str(lease["lease"]), "", "bad", "99999"):
            with self.subTest(value=value):
                self.env["DEVLEASE_LEASE"] = value
                out = self.cli("run", "--kind", "ios", "--ttl", "5m", "--wait", "0s", "--",
                               sys.executable, "-c", "print('started')", timeout=3)
                self.assertEqual(out.returncode, 2, out.stderr)
                self.assertIn("INHERITED_LEASE_REFUSED", out.stderr)
                self.assertEqual(out.stdout, "")
                self.assertEqual(self.rows(), before)
                self.assertEqual(self.rows("waiters"), [])
        self.assertEqual(self.log(), ["boot UDID-PAD"])

    def test_manual_lease_without_pid_survives_its_acquire_process(self):
        first = self.acquire("--device", "UDID-PAD")
        self.assertIsNone(self.rows()[0]["pid"])
        out = self.cli("acquire", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--wait", "0s")
        self.assertEqual(out.returncode, 75)
        self.assertIsNone(self.rows()[0]["released_at"])
        self.assertEqual(self.cli("release", str(first["lease"])).returncode, 0)

    def test_signals_stop_the_owned_command_tree_and_release(self):
        for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
            with self.subTest(signal=sig):
                ready = self.dir / f"signal-{sig}"
                code = ("import os,signal,subprocess,sys,time;from pathlib import Path;"
                        "signal.signal(signal.SIGTERM,signal.SIG_IGN);"
                        "signal.signal(signal.SIGINT,signal.SIG_IGN);"
                        "signal.signal(signal.SIGHUP,signal.SIG_IGN);"
                        "p=subprocess.Popen([sys.executable,'-c','import time;time.sleep(60)']);"
                        f"Path({str(ready)!r}).write_text(str(os.getpid())+' '+str(p.pid));time.sleep(60)")
                run = self.popen("run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--",
                                 sys.executable, "-c", code)
                self.addCleanup(self.stop_process, run)
                self.wait_file(ready, run)
                pids = [int(p) for p in ready.read_text().split()]
                def kill_children(pids=pids):
                    for pid in pids:
                        try:
                            os.kill(pid, signal.SIGKILL)
                        except ProcessLookupError:
                            pass
                self.addCleanup(kill_children)
                run.send_signal(sig)
                _, err = run.communicate(timeout=4)
                self.assertEqual(run.returncode, 128 + sig, err)
                self.assertIsNotNone(self.rows()[-1]["released_at"])
                for pid in pids:
                    # A killed orphan can briefly be a zombie until init reaps it.
                    state = subprocess.run(["ps", "-p", str(pid), "-o", "stat="], capture_output=True, text=True)
                    self.assertTrue(not state.stdout.strip() or state.stdout.strip().startswith("Z"), state.stdout)

    def test_inheritance_from_an_unrelated_live_run_is_refused(self):
        ready = self.dir / "owner-ready"
        code = ("import os,time;from pathlib import Path;"
                f"Path({str(ready)!r}).write_text(os.environ['DEVLEASE_LEASE']);time.sleep(60)")
        owner = self.popen("run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--boot", "--",
                           sys.executable, "-c", code)
        self.addCleanup(self.stop_process, owner)
        self.wait_file(ready, owner)
        self.env.update(DEVLEASE_LEASE=ready.read_text(), DEVLEASE_DEVICE="UDID-PAD", DEVLEASE_SERIAL="UDID-PAD")
        before = self.rows()
        out = self.cli("run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--wait", "0s", "--",
                       sys.executable, "-c", "print('started')", timeout=3)
        self.assertEqual(out.returncode, 2, out.stderr)
        self.assertIn("INHERITED_LEASE_REFUSED", out.stderr)
        self.assertEqual(self.rows(), before)
        self.assertEqual(self.rows("waiters"), [])
        self.assertEqual(self.log(), ["boot UDID-PAD"])
        owner.terminate()
        owner.communicate(timeout=4)

    def test_live_parent_with_incompatible_selectors_is_refused(self):
        choices = ({"--kind": "android"}, {"--profile": "phone"}, {"--os": "26"},
                   {"--device": "UDID-PHONE"})
        commands = []
        for choice in choices:
            flags = {"--kind": "ios", "--profile": "tablet", "--os": "27", "--device": "UDID-PAD", **choice}
            commands.append([str(BINARY), "run",
                             *(part for pair in flags.items() for part in pair), "--ttl", "5m", "--wait", "0s",
                             "--boot", "--", sys.executable, "-c", "print('started')"])
        code = ("import json,subprocess;"
                f"results=[subprocess.run(c,capture_output=True,text=True,timeout=3) for c in {commands!r}];"
                "print(json.dumps([(r.returncode,r.stdout,r.stderr) for r in results]))")
        out = self.cli("run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--boot", "--",
                       sys.executable, "-c", code, timeout=6)
        self.assertEqual(out.returncode, 0, out.stderr)
        for rc, stdout, stderr in json.loads(out.stdout):
            self.assertEqual(rc, 2, stderr)
            self.assertIn("INHERITED_LEASE_REFUSED", stderr)
            self.assertEqual(stdout, "")
        self.assertEqual(len(self.rows()), 1)
        self.assertEqual(self.rows("waiters"), [])
        self.assertEqual(self.log(), ["boot UDID-PAD", "shutdown UDID-PAD"])

    def test_cleanup_process_crash_keeps_an_orphan_backend_lock_until_it_finishes(self):
        lease = self.acquire("--device", "UDID-PAD", "--boot")
        started, resume = self.dir / "backend-started", self.dir / "backend-resume"
        self.real_backend()
        backend_code = (
            "import os,sys,time;from pathlib import Path\n"
            "if sys.argv[2] != 'shutdown': raise SystemExit(0)\n"
            f"Path({str(started)!r}).write_text(str(os.getpid()))\n"
            "deadline=time.monotonic()+8\n"
            f"while not Path({str(resume)!r}).exists() and time.monotonic()<deadline: time.sleep(.02)\n"
            f"with open({str(self.fake.with_suffix('.log'))!r},'a') as log: log.write('shutdown UDID-PAD\\n')\n"
        )
        self.stub("xcrun", backend_code, python=True)
        cleaner = self.popen("release", str(lease["lease"]))
        self.addCleanup(self.stop_process, cleaner)
        self.addCleanup(lambda: resume.parent.exists() and resume.touch())
        self.wait_file(started, cleaner)
        backend_pid = int(started.read_text())
        def stop_backend():
            try:
                os.kill(backend_pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
        self.addCleanup(stop_backend)
        cleaner.kill()
        cleaner.wait(timeout=2)
        out = self.cli("acquire", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--boot",
                       "--wait", ".2s", timeout=2)
        self.assertEqual(out.returncode, 75, out.stderr)
        self.assertTrue(self.rows()[0]["cleanup_pending"])
        self.assertEqual(self.log(), ["boot UDID-PAD"])
        resume.touch()
        cleaner.communicate(timeout=3)
        self.env["DEVLEASE_FAKE_FILE"] = str(self.fake)
        self.acquire("--device", "UDID-PAD", "--boot", "--wait", "1s")
        self.assertEqual(self.log(), ["boot UDID-PAD", "shutdown UDID-PAD", "shutdown UDID-PAD", "boot UDID-PAD"])

    def test_legacy_database_and_unknown_liveness_preserve_the_old_lease(self):
        directory = Path(self.env["DEVLEASE_DIR"])
        directory.mkdir()
        now = time.time()
        with contextlib.closing(sqlite3.connect(directory / "devlease.db")) as con:
            con.executescript("""
                CREATE TABLE devices(id INTEGER PRIMARY KEY, kind TEXT, native_id TEXT, name TEXT,
                  profile TEXT, os TEXT, port INTEGER, present INTEGER DEFAULT 1, UNIQUE(kind,native_id));
                CREATE TABLE leases(id INTEGER PRIMARY KEY, device_id INTEGER, holder TEXT, pid INTEGER,
                  note TEXT DEFAULT '', acquired_at REAL, expires_at REAL, released_at REAL, end_reason TEXT);
                INSERT INTO devices(id,kind,native_id,name,profile,os) VALUES
                  (1,'ios','UDID-PAD','iPad Pro 11-inch (M5)','tablet','27.0');
            """)
            con.execute("INSERT INTO leases(id,device_id,holder,pid,acquired_at,expires_at) VALUES(1,1,'legacy',?,?,?)",
                        (os.getpid(), now, now + 300))
            con.commit()
        out = self.cli("status", "--json", timeout=3)
        self.assertEqual(out.returncode, 0, out.stderr)
        old = self.rows()[0]
        self.assertEqual(old["holder"], "legacy")
        self.assertIsNone(old["released_at"])
        self.assertIsNone(old["pid_start"])
        self.assertEqual(old["run_owner"], 0)
        self.assertEqual(self.log(), [])
        self.assertEqual(self.cli("renew", "1", "--ttl", "10m").returncode, 0)
        self.assertEqual(self.cli("release", "1", "--keep-booted").returncode, 0)
        self.assertEqual(self.log(), [])

    def test_missing_birth_identity_does_not_shutdown_a_live_lease(self):
        lease = self.acquire("--device", "UDID-PAD", "--pid", str(os.getpid()), "--boot")
        with contextlib.closing(sqlite3.connect(Path(self.env["DEVLEASE_DIR"]) / "devlease.db")) as con, con:
            con.execute("UPDATE leases SET pid_start=NULL WHERE id=?", (lease["lease"],))
        out = self.cli("status", "--json", timeout=3)
        self.assertEqual(out.returncode, 0, out.stderr)
        self.assertIsNone(self.rows()[0]["released_at"])
        self.assertEqual(self.log(), ["boot UDID-PAD"])
        self.assertEqual(self.cli("release", str(lease["lease"])).returncode, 0)

    def test_registry_failures_are_diagnostic_and_hook_does_not_block_ordinary_commands(self):
        self.cli("config")
        database = Path(self.env["DEVLEASE_DIR"]) / "devlease.db"
        with contextlib.closing(sqlite3.connect(database)) as con:
            con.execute("BEGIN IMMEDIATE")
            start = time.monotonic()
            event = json.dumps({"tool_name": "Bash", "tool_input": {"command": "git status"}})
            hook = self.cli("hook", "pretool", input=event, timeout=2)
            self.assertEqual(hook.returncode, 0)
            self.assertEqual(hook.stderr, "")
            self.assertEqual(hook.stdout, "")
            self.assertLess(time.monotonic() - start, 1)
            event = json.dumps({"tool_name": "Bash", "tool_input": {"command": "xcrun simctl boot UDID-PAD"}})
            blocked_registry = self.cli("hook", "pretool", input=event, timeout=2)
            self.assertEqual(blocked_registry.returncode, 2)
            self.assertIn("REGISTRY_UNAVAILABLE", blocked_registry.stderr)
            # The probe verifies hook delivery, which does not need a writer lock.
            event = json.dumps({"tool_name": "Bash", "tool_input": {"command": "devlease hook probe"}})
            probe = self.cli("hook", "pretool", input=event, timeout=2)
            self.assertEqual(probe.returncode, 2)
            self.assertIn("GUARD_VERIFIED", probe.stderr)
            acquire = self.cli("run", "--kind", "ios", "--ttl", "5m", "--wait", "0s", "--",
                               sys.executable, "-c", "print('started')", timeout=2)
            self.assertEqual(acquire.returncode, 1)
            self.assertIn("REGISTRY_UNAVAILABLE", acquire.stderr)
            self.assertNotIn("Traceback", acquire.stderr)
            self.assertEqual(acquire.stdout, "")
        self.assertEqual(self.rows(), [])

    def test_signal_during_shutdown_cannot_replace_the_completed_command(self):
        run, resume = self.delayed_cleaner(
            "run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "1m", "--boot",
            "--", sys.executable, "-c", "raise SystemExit(42)")
        run.terminate()
        resume.touch()
        _, err = run.communicate(timeout=5)
        self.assertEqual(run.returncode, 42, err)
        result = self.rows("lease_runs")[-1]
        self.assertEqual((result["reason"], result["exit_code"], result["signal"]),
                         ("command-exited", 42, None))
        self.assertEqual(self.rows()[-1]["cleanup_pending"], 0)
        self.assertEqual(self.log(), ["boot UDID-PAD", "shutdown UDID-PAD"])

    def test_interrupt_during_boot_preserves_exit_code_and_history(self):
        for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
            with self.subTest(signal=sig):
                ready = self.dir / f"boot-{sig}"
                self.operation("boot", started_file=ready, resume_file=self.dir / "never")
                run = self.popen("run", "--kind", "ios", "--ttl", "1m", "--boot",
                                 "--", sys.executable, "-c", "print('unexpected')")
                self.addCleanup(self.stop_process, run)
                self.wait_file(ready, run)
                run.send_signal(sig)
                output, err = run.communicate(timeout=4)
                self.assertEqual(run.returncode, 128 + sig, err)
                self.assertEqual(output, "")
                self.assertIsNotNone(self.rows()[-1]["released_at"])
                result = self.rows("lease_runs")[-1]
                self.assertEqual((result["reason"], result["exit_code"], result["signal"]),
                                 ("interrupted", 128 + sig, int(sig)))

    def test_run_preserves_non_utf8_argument_bytes(self):
        result = self.cli("run", "--kind", "ios", "--ttl", "5m", "--", sys.executable,
                          "-c", "import os,sys; print(os.fsencode(sys.argv[1]).hex())", b"file-\xff")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.strip(), "66696c652dff")

    def test_short_wait_recovers_when_pid_dies_without_writing_the_registry(self):
        owner = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(20)"])
        self.addCleanup(self.stop_process, owner)
        self.acquire("--device", "UDID-PAD", "--pid", str(owner.pid))
        waiter = self.popen("acquire", "--kind", "ios", "--device", "UDID-PAD",
                            "--ttl", "5m", "--wait", ".5s")
        self.addCleanup(self.stop_process, waiter)
        self.assertIn("waiting", waiter.stderr.readline())
        time.sleep(.1)
        owner.terminate()
        owner.wait(timeout=2)
        out, err = waiter.communicate(timeout=3)
        self.assertEqual(waiter.returncode, 0, err)
        self.assertEqual(json.loads(out)["id"], "UDID-PAD")

    def test_run_cancels_a_stalled_initial_sdk_scan(self):
        self.env.pop("DEVLEASE_FAKE_FILE")
        started = self.dir / "scanning"
        self.stub("xcrun", f"touch {shlex.quote(str(started))}; exec sleep 15")
        run = self.popen("run", "--kind", "ios", "--ttl", "5m", "--", "echo", "started")
        self.addCleanup(self.stop_process, run)
        self.wait_file(started, run)
        run.terminate()
        out, err = run.communicate(timeout=2)
        self.assertEqual((run.returncode, out), (143, ""), err)
        self.assertEqual(self.rows(), [])

    def test_relative_registry_uses_physical_parent_of_logical_working_directory(self):
        target = self.dir / "physical" / "work"
        target.mkdir(parents=True)
        link = self.dir / "link"
        link.symlink_to(target, target_is_directory=True)
        self.env.update(PWD=str(link), DEVLEASE_DIR="../state")
        args = ("acquire", "--kind", "ios", "--ttl", "5m", "--device", "UDID-PAD", "--wait", "0")
        first = self.cli(*args, cwd=link)
        self.assertEqual(first.returncode, 0, first.stderr)
        self.env["DEVLEASE_DIR"] = str(target.parent / "state")
        second = self.cli(*args)
        self.assertEqual(second.returncode, 75, second.stderr)
        self.assertFalse((self.dir / "state").exists())

    def test_missing_ownership_token_blocks_reassignment_until_group_exits(self):
        target = self.dir / "physical" / "sub"
        target.mkdir(parents=True)
        link = self.dir / "link"
        link.symlink_to(target, target_is_directory=True)
        self.env["DEVLEASE_DIR"] = str(link / ".." / "pool[1]")
        lease = self.acquire("--device", "UDID-PAD", "--boot")
        other = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(60)"],
                                 start_new_session=True)
        self.addCleanup(self.stop_process, other)
        device_id = self.rows()[0]["device_id"]
        self.assertFalse((self.dir / "pool[1]").exists())
        record = Path(self.env["DEVLEASE_DIR"]) / f"process-{device_id}-unconfirmed.json"
        record.write_text(json.dumps({"pgid": other.pid}))
        refused = self.cli("release", str(lease["lease"]), timeout=3)
        self.assertEqual(refused.returncode, 1, refused.stderr)
        self.assertIn("token is unavailable", refused.stderr)
        self.assertIsNone(other.poll())
        self.assertEqual(self.log(), ["boot UDID-PAD"])
        blocked = self.cli("acquire", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m",
                           "--wait", ".2s", timeout=2)
        self.assertEqual(blocked.returncode, 75, blocked.stderr)
        other.terminate()
        other.communicate(timeout=2)
        self.assertEqual(self.cli("release", str(lease["lease"])).returncode, 0)
        self.assertEqual(self.log(), ["boot UDID-PAD", "shutdown UDID-PAD"])

    def test_status_reports_invalid_inventory_instead_of_stale_success(self):
        self.real_backend()
        self.stub("xcrun", "echo '{bad inventory'")
        with contextlib.closing(sqlite3.connect(Path(self.env["DEVLEASE_DIR"]) / "devlease.db")) as con, con:
            con.execute("DELETE FROM settings WHERE key='synced_ios'")
        status = self.cli("status", "--json")
        self.assertNotEqual(status.returncode, 0)
        self.assertEqual(status.stdout, "")
        self.assertTrue(status.stderr)

    def test_waiting_for_sdk_serials_does_not_hold_the_registry_writer(self):
        self.assertEqual(self.cli("status", "--json").returncode, 0)
        # Discovery is cached. Hold the serial override read open until an
        # independent client has acquired the SQLite writer reservation.
        fifo = self.dir / "serials"
        os.mkfifo(fifo)
        self.env["DEVLEASE_FAKE_FILE"] = str(fifo)
        process = self.popen("acquire", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "1m")
        self.addCleanup(self.stop_process, process)
        deadline = time.monotonic() + 3
        while True:
            try:
                fd = os.open(fifo, os.O_WRONLY | os.O_NONBLOCK)
                break
            except OSError as exc:
                if exc.errno != errno.ENXIO or time.monotonic() >= deadline:
                    raise
                time.sleep(.01)
        with os.fdopen(fd, "w") as stream:
            with contextlib.closing(sqlite3.connect(self.dir / "state/devlease.db", timeout=.2)) as db:
                db.execute("BEGIN IMMEDIATE")
                db.rollback()
            json.dump({"serials": {"UDID-PAD": "overridden"}}, stream)
        stdout, stderr = process.communicate(timeout=3)
        self.assertEqual(process.returncode, 0, stderr)
        self.assertEqual(json.loads(stdout)["serial"], "overridden")

    def test_signal_while_queued_removes_the_waiter_without_starting_a_command(self):
        lease = self.acquire("--device", "UDID-PAD")
        run = self.popen("run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--wait", "20s",
                         "--", sys.executable, "-c", "print('started')")
        self.addCleanup(self.stop_process, run)
        deadline = time.monotonic() + 3
        while time.monotonic() < deadline and not self.rows("waiters"):
            time.sleep(.02)
        self.assertTrue(self.rows("waiters"))
        run.terminate()
        out, err = run.communicate(timeout=3)
        self.assertEqual(run.returncode, 143, err)
        self.assertEqual(out, "")
        self.assertEqual(self.rows("waiters"), [])
        self.assertIsNone(self.rows()[0]["released_at"])
        self.assertEqual(self.log(), [])
        self.cli("release", str(lease["lease"]))

    def test_child_start_failure_releases_the_lease(self):
        out = self.cli("run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--boot", "--",
                       str(self.dir / "missing-command"), timeout=3)
        self.assertEqual(out.returncode, 127, out.stderr)
        self.assertIsNotNone(self.rows()[0]["released_at"])
        self.assertEqual(self.log(), ["boot UDID-PAD", "shutdown UDID-PAD"])

    def test_keep_booted_during_an_unfinished_boot_does_not_issue_a_new_lease(self):
        started, resume = self.dir / "boot-started", self.dir / "boot-resume"
        self.operation("boot", started_file=started, resume_file=resume)
        owner = self.popen("acquire", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--boot")
        self.addCleanup(self.stop_process, owner)
        self.addCleanup(resume.touch)
        self.wait_file(started, owner)
        old = self.rows()[0]["id"]
        self.assertEqual(self.cli("release", str(old), "--keep-booted").returncode, 0)
        contender = self.cli("acquire", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--boot",
                             "--wait", ".2s", timeout=2)
        self.assertEqual(contender.returncode, 75, contender.stderr)
        self.assertEqual(len(self.rows()), 1)
        resume.touch()
        _, err = owner.communicate(timeout=3)
        self.assertEqual(owner.returncode, 1, err)
        self.acquire("--device", "UDID-PAD", "--boot")
        self.assertEqual(self.log(), ["boot UDID-PAD", "boot UDID-PAD"])

    def test_bounded_backend_failure_and_confirmed_already_stopped(self):
        shim = self.dir / "sdk" / "platform-tools"
        shim.mkdir(parents=True)
        self.env.update(ANDROID_HOME=str(self.dir / "sdk"), PATH=str(shim) + os.pathsep + self.env.get("PATH", ""))
        for kind, program, stopped in (("ios", "xcrun", "Unable to shutdown device in current state: Shutdown"),
                                       ("android", "adb", "error: device 'emulator-5554' not found")):
            for case, (body, success) in enumerate((("exit 0", True),
                                  (f"printf '%s\\n' {shlex.quote(stopped)} >&2; exit 1", True),
                                  ("printf 'backend down\\n' >&2; exit 1", False))):
                with self.subTest(kind=kind, body=body):
                    # A failed assertion must not leave a pending lease for the next case.
                    self.env["DEVLEASE_DIR"] = str(self.dir / f"backend-{kind}-{case}")
                    executable = shim / program
                    confirm = (f"if [ \"$3\" = get-state ]; then printf '%s\\n' {shlex.quote(stopped)} >&2; exit 1; fi\n"
                               if kind == "android" and body == "exit 0" else "")
                    if kind == "android" and body == "exit 0":
                        confirm += 'if [ "$4" = avd ]; then echo Pixel_8_API_35; exit 0; fi\n'
                    executable.write_text(f"#!/bin/sh\n{confirm}{body}\n")
                    executable.chmod(0o755)
                    acquired = self.cli("acquire", "--kind", kind, "--ttl", "5m", "--wait", "0s")
                    self.assertEqual(acquired.returncode, 0, acquired.stderr)
                    lease = json.loads(acquired.stdout)
                    self.env.pop("DEVLEASE_FAKE_FILE")
                    released = self.cli("release", str(lease["lease"]), timeout=5)
                    self.assertEqual(released.returncode, 0 if success else 1, released.stderr)
                    self.assertEqual(json.loads(released.stdout)["cleanup_pending"], not success)
                    if not success:
                        self.assertIn("backend down", released.stderr)
                    # Still verify that the normal fake backend can recover a failed shutdown.
                    self.env["DEVLEASE_FAKE_FILE"] = str(self.fake)
                    self.assertEqual(self.cli("release", str(lease["lease"])).returncode, 0)

    def test_android_refused_console_requires_confirmation_for_the_same_serial(self):
        self.cli("status", "--json")
        del self.env["DEVLEASE_FAKE_FILE"]
        avds = Path(self.env["ANDROID_AVD_HOME"])
        avds.mkdir()
        (avds / "Pixel.ini").touch()
        adb = Path(self.env["ANDROID_HOME"]) / "platform-tools" / "adb"
        adb.parent.mkdir(parents=True)
        adb.write_text("""#!/bin/sh
if [ "$1" = devices ]; then
  echo 'List of devices attached'
  echo 'emulator-5554 device'
  exit 0
fi
if [ "$4" = avd ] && [ -z "$ADB_STATE" ]; then echo Pixel_8_API_35; exit 0; fi
case "$3" in
  emu) echo "error: could not connect to TCP port ${2#emulator-}: Connection refused" >&2 ;;
  get-state)
    if [ "$ADB_EXIT" = 0 ]; then echo "$ADB_STATE"; exit 0; fi
    echo "$ADB_STATE" >&2 ;;
  *) echo "unexpected adb command" >&2 ;;
esac
exit 1
""")
        adb.chmod(0o755)
        acquired = self.cli("acquire", "--kind", "android", "--ttl", "5m")
        self.assertEqual(acquired.returncode, 0, acquired.stderr)
        lease = json.loads(acquired.stdout)

        for state, code in (("device", "0"), ("error: device offline", "1"),
                            ("error: device 'emulator-9998' not found", "1")):
            with self.subTest(state=state):
                self.env.update(ADB_STATE=state, ADB_EXIT=code)
                out = self.cli("release", str(lease["lease"]), timeout=3)
                self.assertEqual(out.returncode, 1, out.stderr)
                self.assertTrue(json.loads(out.stdout)["cleanup_pending"])

        self.env.update(ADB_STATE=f"error: device '{lease['serial']}' not found", ADB_EXIT="1")
        retry = self.cli("release", str(lease["lease"]), timeout=3)
        self.assertEqual(retry.returncode, 0, retry.stderr)
        status = self.cli("status", "--json", timeout=3)
        self.assertNotIn("CLEANUP_PENDING", status.stderr)
        self.assertIsNone(json.loads(status.stdout)["devices"][0]["lease"])

    def test_android_boot_timeout_reports_failure_and_stops_its_own_startup_process(self):
        # Both SDK executables are fixtures; no host SDK or real device is accessed.
        self.real_backend()
        sdk = self.dir / "sdk"
        emulator, adb = sdk / "emulator" / "emulator", sdk / "platform-tools" / "adb"
        pid_file = self.dir / "startup-pid"
        for executable, body in ((emulator, f"printf '%s' \"$$\" > {shlex.quote(str(pid_file))}\nexec sleep 60"),
                                  (adb, "echo \"error: device 'emulator-5554' not found\" >&2; exit 1")):
            executable.parent.mkdir(parents=True, exist_ok=True)
            executable.write_text(f"#!/bin/sh\n{body}\n")
            executable.chmod(0o755)
        self.env["ANDROID_HOME"] = str(sdk)
        try:
            out = self.cli("run", "--kind", "android", "--ttl", "2s", "--boot",
                           "--", sys.executable, "-c", "print('started')", timeout=6)
            self.assertEqual(out.returncode, 1, out.stderr)
            self.assertNotIn("Traceback", out.stderr)
            self.assertIn("could not boot", out.stderr)
            self.assertEqual(out.stdout, "")
            self.assertIsNotNone(self.rows()[0]["released_at"])
            pid = int(pid_file.read_text())
            state = subprocess.run(["ps", "-p", str(pid), "-o", "stat="], capture_output=True, text=True)
            self.assertTrue(not state.stdout.strip() or state.stdout.strip().startswith("Z"), state.stdout)
        finally:
            if pid_file.exists():
                try:
                    os.kill(int(pid_file.read_text()), signal.SIGKILL)
                except ProcessLookupError:
                    pass

    def test_android_does_not_reuse_or_kill_a_different_avd_on_the_same_port(self):
        self.cli("status", "--json")
        adb = Path(self.env["ANDROID_HOME"]) / "platform-tools" / "adb"
        adb.parent.mkdir(parents=True)
        killed = self.dir / "wrong-kill"
        adb.write_text(f"""#!/bin/sh
if [ "$4" = kill ]; then touch {shlex.quote(str(killed))}; exit 1; fi
if [ "$4" = avd ]; then echo Other_AVD; else echo 1; fi
""")
        adb.chmod(0o755)
        del self.env["DEVLEASE_FAKE_FILE"]
        out = self.cli("acquire", "--kind", "android", "--ttl", "5m", "--boot", timeout=4)
        self.assertEqual(out.returncode, 1, out.stderr)
        self.assertIn("Other_AVD", out.stderr)
        self.assertFalse(killed.exists())
        self.assertTrue(self.rows()[0]["cleanup_pending"])

    def test_android_boot_reuses_a_ready_device_without_a_second_emulator(self):
        self.real_backend()
        sdk = self.dir / "sdk"
        marker, stopped = self.dir / "unexpected-emulator", self.dir / "emulator-stopped"
        adb_body = (f'if [ -f {shlex.quote(str(stopped))} ]; then '
                    'echo "error: device \'emulator-5554\' not found" >&2; exit 1; fi\n'
                    'if [ "$4" = avd ]; then echo Pixel_8_API_35; '
                    f'elif [ "$4" = kill ]; then touch {shlex.quote(str(stopped))}; '
                    'else echo 1; fi')
        for suffix, body in (("emulator/emulator", f"touch {shlex.quote(str(marker))}; exit 1"),
                             ("platform-tools/adb", adb_body)):
            executable = sdk / suffix
            executable.parent.mkdir(parents=True, exist_ok=True)
            executable.write_text(f"#!/bin/sh\n{body}\n")
            executable.chmod(0o755)
        self.env["ANDROID_HOME"] = str(sdk)
        out = self.cli("run", "--kind", "android", "--ttl", "5m", "--boot",
                       "--", sys.executable, "-c", "print('started')", timeout=3)
        self.assertEqual(out.returncode, 0, out.stderr)
        self.assertEqual(out.stdout.strip(), "started")
        self.assertFalse(marker.exists(), "already booted AVD must not be started twice")

    def test_killed_supervisor_cannot_leave_a_command_or_open_pipes_after_release(self):
        ready = self.dir / "supervisor-command"
        command = ("import os,time;from pathlib import Path;"
                   f"Path({str(ready)!r}).write_text(str(os.getpid())+' '+str(os.getppid()));time.sleep(60)")
        owner = self.popen("run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--boot",
                           "--", sys.executable, "-c", command)
        self.addCleanup(self.stop_process, owner)
        self.wait_file(ready, owner)
        pid, supervisor = map(int, ready.read_text().split())
        def cleanup():
            try:
                os.kill(pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
        self.addCleanup(cleanup)
        os.kill(supervisor, signal.SIGKILL)
        _, err = owner.communicate(timeout=4)
        self.assertEqual(owner.returncode, 137, err)
        state = subprocess.run(["ps", "-p", str(pid), "-o", "stat="], capture_output=True, text=True)
        self.assertTrue(not state.stdout.strip() or state.stdout.strip().startswith("Z"), state.stdout)
        self.assertIsNotNone(self.rows()[0]["released_at"])
        self.acquire("--device", "UDID-PAD", "--wait", "1s")
        self.assertEqual(self.log(), ["boot UDID-PAD", "shutdown UDID-PAD"])

    def test_keep_booted_release_stops_owned_work_without_shutdown(self):
        ready = self.dir / "kept-command"
        command = ("import os,time;from pathlib import Path;"
                   f"Path({str(ready)!r}).write_text(str(os.getpid()));time.sleep(60)")
        owner = self.popen("run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--boot",
                           "--", sys.executable, "-c", command)
        self.addCleanup(self.stop_process, owner)
        self.wait_file(ready, owner)
        pid = int(ready.read_text())
        def cleanup():
            try:
                os.kill(pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
        self.addCleanup(cleanup)
        kept = self.cli("release", str(self.rows()[0]["id"]), "--keep-booted", timeout=3)
        self.assertEqual(kept.returncode, 0, kept.stderr)
        owner.communicate(timeout=3)
        self.acquire("--device", "UDID-PAD", "--wait", "1s")
        self.assertEqual(self.log(), ["boot UDID-PAD"])

    def check_android_startup_crash(self, victim, manual=False):
        self.real_backend()
        sdk = self.dir / "sdk"
        ready, resume, late = (self.dir / name for name in ("startup-owner", "startup-resume", "late-boot"))
        emulator = sdk / "emulator" / "emulator"
        adb = sdk / "platform-tools" / "adb"
        emulator.parent.mkdir(parents=True)
        adb.parent.mkdir(parents=True)
        emulator.write_text(f"#!{sys.executable}\nimport os,signal,time\nfrom pathlib import Path\n"
                            "signal.signal(signal.SIGTERM,signal.SIG_IGN)\n"
                            f"Path({str(ready)!r}).write_text(str(os.getpid())+' '+str(os.getppid()))\n"
                            f"while not Path({str(resume)!r}).exists(): time.sleep(.02)\n"
                            f"Path({str(late)!r}).touch()\ntime.sleep(60)\n")
        adb.write_text("""#!/bin/sh
if [ "$1" = devices ]; then
  echo 'List of devices attached'
  echo 'emulator-5554 device'
  exit 0
fi
if [ "$4" = avd ]; then echo Pixel_8_API_35; exit 0; fi
echo "error: device 'emulator-5554' not found" >&2
exit 1
""")
        for executable in (emulator, adb):
            executable.chmod(0o755)
        self.env["ANDROID_HOME"] = str(sdk)
        args = (["acquire", "--kind", "android", "--ttl", "5m", "--boot"] if manual else
                ["run", "--kind", "android", "--ttl", "5m", "--boot", "--",
                 sys.executable, "-c", "print('unexpected command')"])
        owner = self.popen(*args)
        self.addCleanup(self.stop_process, owner)
        self.wait_file(ready, owner)
        pid, observer = map(int, ready.read_text().split())
        def cleanup():
            try:
                os.kill(pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
        self.addCleanup(cleanup)
        if victim in ("owner", "both"):
            owner.kill()
        if victim in ("observer", "both"):
            os.kill(observer, signal.SIGKILL)
        out, _ = owner.communicate(timeout=3)
        self.assertNotIn("unexpected command", out)
        if manual:
            self.assertIsNone(self.rows()[0]["pid"])
            self.assertIsNone(self.rows()[0]["released_at"])
            released = self.cli("release", str(self.rows()[0]["id"]), timeout=3)
            self.assertIn(released.returncode, (0, 1), released.stderr)
        acquired = self.cli("acquire", "--kind", "android", "--ttl", "5m", "--wait", "2s", timeout=4)
        self.assertEqual(acquired.returncode, 0, acquired.stderr)
        state = subprocess.run(["ps", "-p", str(pid), "-o", "stat="], capture_output=True, text=True)
        self.assertTrue(not state.stdout.strip() or state.stdout.strip().startswith("Z"),
                        "startup process survived device reassignment")
        resume.touch()
        time.sleep(.1)
        self.assertFalse(late.exists(), "the previous owner's emulator started after a new lease")
        self.assertEqual(list(Path(self.env["DEVLEASE_DIR"]).glob("process-*")), [])

    def test_android_owner_kill_during_startup_cannot_start_after_reassignment(self):
        self.check_android_startup_crash("owner")

    def test_android_ready_handoff_preserves_keep_booted_and_reuses_the_emulator(self):
        self.real_backend()
        sdk = self.dir / "sdk"
        ready, starts = self.dir / "ready-emulator", self.dir / "emulator-starts"
        emulator, adb = sdk / "emulator/emulator", sdk / "platform-tools/adb"
        for executable in (emulator, adb):
            executable.parent.mkdir(parents=True, exist_ok=True)
        emulator.write_text(f"#!{sys.executable}\nimport os,time\nfrom pathlib import Path\n"
                            f"Path({str(ready)!r}).write_text(str(os.getpid()))\n"
                            f"with Path({str(starts)!r}).open('a') as log: log.write('start\\n')\n"
                            "time.sleep(60)\n")
        adb.write_text(f"#!{sys.executable}\nimport os,signal,sys\nfrom pathlib import Path\n"
                       f"ready=Path({str(ready)!r})\n"
                       "if sys.argv[1:]==['devices']: print('List of devices attached'); sys.exit(0)\n"
                       "if sys.argv[3:]==['emu','avd','name'] and ready.exists(): print('Pixel_8_API_35'); sys.exit(0)\n"
                       "if sys.argv[3:5]==['emu','kill']:\n"
                       " try: os.kill(int(ready.read_text()),signal.SIGTERM)\n"
                       " except ProcessLookupError: pass\n"
                       " ready.unlink(missing_ok=True)\n"
                       "elif sys.argv[3]=='shell' and ready.exists(): print('1'); sys.exit(0)\n"
                       "print(\"error: device 'emulator-5554' not found\",file=sys.stderr)\nsys.exit(1)\n")
        for executable in (emulator, adb):
            executable.chmod(0o755)
        self.env["ANDROID_HOME"] = str(sdk)
        def cli(*args):
            return self.cli(*args, timeout=4)
        try:
            acquired = cli("acquire", "--kind", "android", "--ttl", "5m", "--boot")
            self.assertEqual(acquired.returncode, 0, acquired.stderr)
            lease = json.loads(acquired.stdout)["lease"]
            self.assertEqual(list(Path(self.env["DEVLEASE_DIR"]).glob("process-*")), [])
            pid = int(ready.read_text())
            os.kill(pid, 0)
            kept = cli("release", str(lease), "--keep-booted")
            self.assertEqual(kept.returncode, 0, kept.stderr)
            os.kill(pid, 0)
            reused = cli("acquire", "--kind", "android", "--ttl", "5m", "--boot")
            self.assertEqual(reused.returncode, 0, reused.stderr)
            self.assertEqual(starts.read_text().splitlines(), ["start"])
            released = cli("release", str(json.loads(reused.stdout)["lease"]))
            self.assertEqual(released.returncode, 0, released.stderr)
        finally:
            if ready.exists():
                try:
                    os.kill(int(ready.read_text()), signal.SIGKILL)
                except ProcessLookupError:
                    pass

    def test_android_observer_kill_during_startup_stops_the_owned_emulator(self):
        self.check_android_startup_crash("observer")

    def test_android_owner_and_observer_crash_is_recovered_before_reassignment(self):
        self.check_android_startup_crash("both")

    def test_crashed_manual_android_acquire_stays_leased_until_explicit_release(self):
        self.check_android_startup_crash("owner", manual=True)

    def test_owner_and_supervisor_crash_is_cleaned_before_a_same_attempt_acquire(self):
        ready = self.dir / "double-crash"
        command = ("import os,signal,time;from pathlib import Path;"
                   "signal.signal(signal.SIGTERM,signal.SIG_IGN);"
                   f"Path({str(ready)!r}).write_text(str(os.getpid())+' '+str(os.getppid()));time.sleep(60)")
        owner = self.popen("run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m", "--boot",
                           "--", sys.executable, "-c", command)
        self.addCleanup(self.stop_process, owner)
        self.wait_file(ready, owner)
        pid, observer = map(int, ready.read_text().split())
        def cleanup():
            try:
                os.kill(pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
        self.addCleanup(cleanup)
        owner.kill()
        os.kill(observer, signal.SIGKILL)
        self.acquire("--device", "UDID-PAD", "--wait", "2s", "--boot")
        owner.communicate(timeout=3)
        self.assertEqual(self.rows()[0]["end_reason"], "holder-dead")
        self.assertEqual(self.log(), ["boot UDID-PAD", "shutdown UDID-PAD", "boot UDID-PAD"])
        self.assertEqual(list(Path(self.env["DEVLEASE_DIR"]).glob("process-*")), [])

    def test_stopped_supervisor_cannot_disable_the_owner_deadline(self):
        ready = self.dir / "stopped-observer"
        command = ("import os,time;from pathlib import Path;"
                   f"Path({str(ready)!r}).write_text(str(os.getppid()));time.sleep(60)")
        owner = self.popen("run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", ".5s", "--",
                           sys.executable, "-c", command)
        self.addCleanup(self.stop_process, owner)
        self.wait_file(ready, owner)
        observer = int(ready.read_text())
        def cleanup_stopped_group():
            if owner.poll() is None:
                self.cli("release", str(self.rows()[0]["id"]), timeout=3)
        self.addCleanup(cleanup_stopped_group)
        os.kill(observer, signal.SIGSTOP)
        _, err = owner.communicate(timeout=4)
        self.assertEqual(owner.returncode, 124, err)
        self.assertIn("ran out", err)
        self.assertIsNotNone(self.rows()[0]["released_at"])
        self.assertEqual(list(Path(self.env["DEVLEASE_DIR"]).glob("process-*")), [])


class Retention(Base):
    def database(self):
        return contextlib.closing(sqlite3.connect(Path(self.env["DEVLEASE_DIR"]) / "devlease.db"))

    def report(self, *args):
        result = self.cli("db", *args)
        self.assertEqual(result.returncode, 0, result.stderr)
        return json.loads(result.stdout)

    def test_preview_protects_active_recent_pending_and_incomplete_work(self):
        self.cli("config")
        now = time.time()
        old = now - 15 * 86400
        with self.database() as con:
            con.execute("INSERT INTO devices(id,kind,native_id,name,profile) VALUES(1,'ios','test','test','phone')")
            for i, released, pending in [(1, old, 0), (2, now-13*86400, 0), (3, None, 0),
                                         (4, old, 1), (5, old, 0)]:
                con.execute("INSERT INTO leases(id,device_id,holder,acquired_at,expires_at,released_at,cleanup_pending) "
                            "VALUES(?,1,'holder',?,?,?,?)", (i, old, now+60, released, pending))
            for i, finished in [(1, old), (5, None)]:
                con.execute("INSERT INTO lease_runs(lease_id,borrowed,context,created_at,finished_at) "
                            "VALUES(?,0,'{}',?,?)", (i, old, finished))
                con.execute("INSERT INTO lease_events(lease_id,at,event) VALUES(?,?,'acquired')", (i, old))
            for status in ("pending", "approved", "created", "failed", "rejected"):
                con.execute("INSERT INTO requests(kind,name,profile,os,holder,reason,status,created_at,decided_at) "
                            "VALUES('ios','test','phone','27','test','reason',?,?,?)", (status, old, old))
            con.commit()
        counts = {"leases": 1, "lease_events": 1, "lease_runs": 1, "requests": 3}
        self.assertEqual(self.report("prune", "--dry-run"), counts)
        self.assertEqual(self.report("stats")["leases"], 5)
        self.assertEqual(self.report("prune"), counts)
        with self.database() as con:
            self.assertEqual(con.execute("SELECT id FROM leases ORDER BY id").fetchall(), [(2,), (3,), (4,), (5,)])
            self.assertEqual(con.execute("SELECT status FROM requests ORDER BY id").fetchall(),
                             [("pending",), ("approved",)])
            self.assertEqual(con.execute("PRAGMA foreign_key_check").fetchall(), [])
        self.assertEqual(self.report("prune"), dict.fromkeys(counts, 0))

    def test_automatic_prune_is_daily_and_never_reuses_published_ids(self):
        first = self.acquire("--device", "UDID-PAD")
        self.cli("release", str(first["lease"]))
        with self.database() as con:
            old = time.time() - 15 * 86400
            con.execute("UPDATE leases SET released_at=?", (old,))
            con.execute("UPDATE lease_events SET at=?", (old,))
            con.execute("INSERT INTO requests(id,kind,name,profile,os,holder,reason,status,created_at,decided_at) "
                        "VALUES(77,'ios','old','phone','27','test','reason','rejected',?,?)", (old, old))
            con.execute("DELETE FROM settings WHERE key='last_prune'")
            con.commit()
        status = self.cli("status", "--json")
        self.assertEqual(json.loads(status.stdout)["history"], [])
        self.assertEqual(self.report("stats")["requests"], 0)
        new = self.acquire("--device", "UDID-PAD")
        self.assertGreater(new["lease"], first["lease"])
        self.assertEqual(self.cli("release", str(first["lease"])).returncode, 2)
        self.cli("config", "max_devices_android", "1")
        result = self.cli("request-device", "--kind", "android", "--name", "New", "--profile", "new",
                          "--os", "38", "--reason", "test")
        self.assertGreater(json.loads(result.stdout)["request"], 77)
        with self.database() as con:
            con.execute("UPDATE requests SET status='failed', decided_at=?", (old,))
            con.commit()
        self.cli("status", "--json")
        self.assertEqual(self.report("stats")["requests"], 1)
        self.assertEqual(self.cli("config", "history_retention_days", "0").returncode, 2)
        self.assertEqual(self.cli("config", "history_retention_days", "30").returncode, 0)
        self.assertEqual(self.report("prune", "--dry-run")["requests"], 0)


class History(Base):
    def history(self):
        out = self.cli("history", "--json")
        self.assertEqual(out.returncode, 0, out.stderr)
        return json.loads(out.stdout)

    def test_release_history_separates_declared_holder_and_launch_context(self):
        self.env["ORCA_SESSION_ID"] = "history-fixture-session"
        lease = self.acquire("--device", "UDID-PAD", "--note", "PRIVATE-NOTE")
        self.cli("renew", str(lease["lease"]), "--ttl", "2m")
        self.cli("release", str(lease["lease"]), "--keep-booted")
        self.cli("release", str(lease["lease"]))
        record = self.history()[0]
        self.assertEqual(record["id"], lease["lease"])
        self.assertEqual(record["holder"], "test")
        self.assertEqual(record["end_reason"], "released")
        self.assertEqual(record["context"]["cwd"], str(ROOT))
        self.assertEqual(record["context"]["project"], str(ROOT))
        self.assertEqual(record["context"]["session_id"], "history-fixture-session")
        self.assertEqual(record["context"]["session_source"], "ORCA_SESSION_ID")
        self.assertIsInstance(record["context"]["pid"], int)
        self.assertEqual(record["context"]["liveness"], "dead")
        self.assertIsNone(record["owner_pid"])
        self.assertEqual(record["owner_liveness"], "unknown")
        self.assertGreaterEqual(record["wait_seconds"], 0)
        self.assertIsNone(record["runtime_seconds"])
        self.assertGreater(record["lease_seconds"], 0)
        self.assertEqual([e["event"] for e in record["events"]],
                         ["acquired", "renewed", "released"])
        self.assertEqual(record["events"][-1]["shutdown"], False)
        self.assertNotIn("PRIVATE-NOTE", json.dumps(record))
        text = self.cli("history")
        self.assertEqual(text.returncode, 0, text.stderr)
        self.assertIn(f"#{lease['lease']}", text.stdout)

    def test_run_history_distinguishes_child_codes_from_registry_expiry(self):
        for code in (0, 7, 75, 124, 143):
            with self.subTest(code=code):
                out = self.cli("run", "--kind", "ios", "--ttl", "3s", "--",
                               sys.executable, "-c", f"import time;time.sleep(.12);raise SystemExit({code})")
                self.assertEqual(out.returncode, code, out.stderr)
                record = self.history()[0]
                run = record["runs"][0]
                self.assertEqual(run["reason"], "command-exited")
                self.assertEqual(run["exit_code"], code)
                self.assertIsNone(run["signal"])
                self.assertGreaterEqual(record["runtime_seconds"], .12)
                self.assertLess(record["wait_seconds"], record["runtime_seconds"])
        out = self.cli("run", "--kind", "ios", "--ttl", ".3s", "--",
                       sys.executable, "-c", "import time;time.sleep(10)", timeout=4)
        self.assertEqual(out.returncode, 124, out.stderr)
        self.assertEqual(self.history()[0]["runs"][0]["reason"], "expired")
        out = self.cli("run", "--kind", "ios", "--ttl", "3s", "--", "/missing-history-command")
        self.assertEqual(out.returncode, 127, out.stderr)
        run = self.history()[0]["runs"][0]
        self.assertEqual(run["reason"], "startup-error")
        self.assertIsNone(run["runtime_seconds"])

    def test_events_and_history_never_store_command_environment_or_output(self):
        secret = "SENSITIVE-HISTORY-MARKER"
        self.env["PRIVATE_API_KEY"] = secret
        out = self.cli("run", "--kind", "ios", "--ttl", "3s", "--note", secret, "--",
                       sys.executable, "-c", f"print({secret!r});raise SystemExit(7)")
        self.assertEqual(out.returncode, 7, out.stderr)
        self.assertIn(secret, out.stdout)
        self.assertNotIn(secret, json.dumps(self.history()))
        with contextlib.closing(sqlite3.connect(Path(self.env["DEVLEASE_DIR"]) / "devlease.db")) as con:
            for table in ("lease_events", "lease_runs"):
                self.assertNotIn(secret, repr(con.execute(f"SELECT * FROM {table}").fetchall()))

    def test_nested_run_records_its_own_context_and_runtime_without_ending_parent(self):
        nested = [str(BINARY), "run", "--kind", "ios", "--ttl", "2s", "--",
                  sys.executable, "-c", "import time;time.sleep(.1);raise SystemExit(7)"]
        command = ("import os,subprocess;os.environ['DEVLEASE_HOLDER']='nested-label';"
                   "os.environ['ORCA_SESSION_ID']='nested-session';"
                   f"subprocess.run({nested!r},check=False)")
        out = self.cli("run", "--kind", "ios", "--ttl", "3s", "--", sys.executable, "-c", command)
        self.assertEqual(out.returncode, 0, out.stderr)
        records = self.history()
        self.assertEqual(len(records), 1)
        self.assertEqual(records[0]["holder"], "test")
        outer, inner = records[0]["runs"]
        self.assertFalse(outer["borrowed"])
        self.assertTrue(inner["borrowed"])
        self.assertEqual(inner["context"]["session_id"], "nested-session")
        self.assertEqual(inner["exit_code"], 7)
        self.assertLess(inner["runtime_seconds"], outer["runtime_seconds"])
        self.assertEqual([e["event"] for e in records[0]["events"]].count("released"), 1)

    def test_wait_duration_is_separate_from_runtime(self):
        lease = self.acquire("--device", "UDID-PAD")
        waiter = self.popen("run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "3s",
                            "--wait", "3s", "--", sys.executable, "-c", "import time;time.sleep(.1)")
        self.addCleanup(Lifecycle.stop_process, self, waiter)
        deadline = time.monotonic() + 2
        while time.monotonic() < deadline:
            state = json.loads(self.cli("status", "--json").stdout)
            if state["waiters"]:
                break
        else:
            self.fail("run never joined the queue")
        time.sleep(.4)
        self.cli("release", str(lease["lease"]))
        _, err = waiter.communicate(timeout=5)
        self.assertEqual(waiter.returncode, 0, err)
        record = self.history()[0]
        self.assertGreaterEqual(record["wait_seconds"], .4)
        self.assertLess(record["runtime_seconds"], record["wait_seconds"])

    def test_expiry_death_and_cleanup_events_are_idempotent_and_sanitized(self):
        lease = self.acquire("--device", "UDID-PAD", ttl=".1s")
        time.sleep(.15)
        self.cli("status", "--json")
        self.cli("status", "--json")
        record = self.history()[0]
        self.assertEqual(record["end_reason"], "expired")
        self.assertEqual([e["event"] for e in record["events"]],
                         ["acquired", "expired", "cleanup-completed"])
        dead = subprocess.Popen([sys.executable, "-c", "pass"])
        dead.wait()
        self.acquire("--device", "UDID-PAD", "--pid", str(dead.pid))
        self.cli("status", "--json")
        self.assertEqual(self.history()[0]["end_reason"], "holder-dead")
        manual = self.acquire("--device", "UDID-PAD")
        self.operation("shutdown", error="PRIVATE-BACKEND-OUTPUT")
        out = self.cli("release", str(manual["lease"]))
        self.assertEqual(out.returncode, 1, out.stderr)
        record = self.history()[0]
        self.assertTrue(record["cleanup_pending"])
        self.assertEqual(record["events"][-1]["event"], "cleanup-failed")
        self.assertNotIn("PRIVATE-BACKEND-OUTPUT", json.dumps(record))
        self.operation("shutdown")
        self.cli("release", str(manual["lease"]))
        self.assertEqual(self.history()[0]["events"][-1]["event"], "cleanup-completed")

    def test_signal_and_hard_death_are_observations_not_inferred_exit_codes(self):
        for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP, signal.SIGKILL):
            with self.subTest(signal=sig):
                ready = self.dir / f"history-ready-{sig}"
                run = self.popen("run", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5s", "--",
                                 sys.executable, "-c", "import time;from pathlib import Path;"
                                 f"Path({str(ready)!r}).touch();time.sleep(20)")
                self.addCleanup(Lifecycle.stop_process, self, run)
                Lifecycle.wait_file(self, ready, run)
                os.kill(run.pid, sig)
                _, err = run.communicate(timeout=5)
                self.cli("status", "--json")
                record = self.history()[0]
                detail = record["runs"][0]
                if sig == signal.SIGKILL:
                    self.assertEqual(record["end_reason"], "holder-dead")
                    self.assertIsNone(detail["runtime_seconds"])
                    self.assertIsNone(detail["exit_code"])
                    self.assertEqual(detail["reason"], "unknown")
                else:
                    self.assertEqual(run.returncode, 128 + sig, err)
                    self.assertEqual(detail["reason"], "interrupted")
                    self.assertEqual(detail["signal"], sig)

    def test_old_database_history_keeps_unknown_facts_and_does_not_inspect_devices(self):
        state = Path(self.env["DEVLEASE_DIR"])
        state.mkdir()
        with contextlib.closing(sqlite3.connect(state / "devlease.db")) as con:
            con.executescript("""
                CREATE TABLE devices(id INTEGER PRIMARY KEY, kind TEXT, native_id TEXT, name TEXT,
                  profile TEXT, os TEXT, port INTEGER, present INTEGER DEFAULT 1, UNIQUE(kind,native_id));
                CREATE TABLE leases(id INTEGER PRIMARY KEY, device_id INTEGER, holder TEXT, pid INTEGER,
                  note TEXT DEFAULT '', acquired_at REAL, expires_at REAL, released_at REAL, end_reason TEXT);
                INSERT INTO devices VALUES(1,'ios','OLD','Old device','phone','27',NULL,1);
                INSERT INTO leases VALUES(1,1,'last-label',NULL,'PRIVATE-OLD-NOTE',100,200,150,'released');
                INSERT INTO leases VALUES(2,1,'legacy-active',NULL,'',100,99999999999,NULL,NULL);
            """)
        self.fake.write_text("invalid JSON must never be read by history")
        before = self.log()
        records = self.history()
        old = records[1]
        self.assertIsNone(old["context"])
        self.assertIsNone(old["wait_seconds"])
        self.assertIsNone(old["runtime_seconds"])
        self.assertEqual(old["owner_liveness"], "unknown")
        self.assertEqual(old["lease_seconds"], 50)
        self.assertEqual(old["events"], [])
        self.assertNotIn("PRIVATE-OLD-NOTE", json.dumps(records))
        self.assertEqual(self.log(), before)
        self.assertIsNone(records[0]["end_reason"])
        self.assertEqual(self.history()[1], old)
        limited = self.cli("history", "--json", "--limit", "1")
        self.assertEqual(len(json.loads(limited.stdout)), 1)
        self.assertEqual(self.cli("history", "--limit", "0").returncode, 2)

    def test_boot_error_has_a_safe_event_and_does_not_claim_command_runtime(self):
        self.operation("boot", error="PRIVATE-BOOT-OUTPUT")
        for action in ("acquire", "run"):
            args = [action, "--kind", "ios", "--ttl", "3s", "--boot"]
            if action == "run":
                args += ["--", sys.executable, "-c", "raise SystemExit(99)"]
            out = self.cli(*args)
            self.assertEqual(out.returncode, 1, out.stderr)
            record = self.history()[0]
            self.assertIn("boot-failed", [e["event"] for e in record["events"]])
            self.assertIsNone(record["runtime_seconds"])
            self.assertNotIn("PRIVATE-BOOT-OUTPUT", json.dumps(record))
            if action == "run":
                self.assertEqual(record["runs"][0]["reason"], "startup-error")

    def test_child_signal_is_distinct_from_a_command_returning_128_plus_signal(self):
        out = self.cli("run", "--kind", "ios", "--ttl", "3s", "--", sys.executable, "-c",
                       "import os,signal;os.kill(os.getpid(),signal.SIGTERM)")
        self.assertEqual(out.returncode, 143, out.stderr)
        run = self.history()[0]["runs"][0]
        self.assertEqual(run["reason"], "command-signaled")
        self.assertEqual(run["signal"], signal.SIGTERM)


class Requests(Base):
    def request(self, *extra):
        return self.cli("request-device", "--kind", "android", "--reason", "needs API 36", *extra)

    def test_missing_device_is_created_and_then_leasable(self):
        out = self.request("--name", "Pixel_9_API_36", "--profile", "pixel_9", "--os", "36")
        self.assertEqual(out.returncode, 0, out.stderr)
        self.assertEqual(json.loads(out.stdout)["status"], "created")
        self.assertIn("create Pixel_9_API_36", self.log())
        lease = self.cli("acquire", "--kind", "android", "--ttl", "5m", "--device", "Pixel_9_API_36")
        self.assertEqual(lease.returncode, 0, lease.stderr)

    def test_registration_waits_for_the_created_udid_not_a_duplicate_name(self):
        self.env.pop("DEVLEASE_FAKE_FILE")
        inventory = self.dir / "ios-registration.json"
        peer = {"udid": "OTHER", "name": "Twin", "state": "Shutdown"}
        inventory.write_text(json.dumps({"devices": {
            "com.apple.CoreSimulator.SimRuntime.iOS-29-0": [peer]}}))
        created = self.dir / "created-count"
        self.stub("xcrun",
                  'if [ "$2" = list ] && [ "$3" = devicetypes ]; then\n'
                  ' echo \'{"devicetypes":[{"name":"New model","identifier":"model"}]}\'; exit 0\n'
                  'fi\n'
                  # The namesake appears only after creation has been requested.
                  'if [ "$2" = list ]; then if [ -f ' + shlex.quote(str(created)) + ' ]; then cat ' +
                  shlex.quote(str(inventory)) + '; else echo \'{"devices":{}}\'; fi; exit 0; fi\n'
                  'if [ "$2" = create ]; then echo create >> ' + shlex.quote(str(created)) +
                  '; echo CREATED; exit 0; fi\nexit 97')
        out = self.cli("request-device", "--kind", "ios", "--name", "Twin", "--profile", "New model",
                       "--os", "29", "--reason", "reason")
        self.assertEqual(out.returncode, 1, out.stderr)
        result = json.loads(out.stdout)
        self.assertEqual(result["status"], "approved")
        inventory.write_text(json.dumps({"devices": {
            "com.apple.CoreSimulator.SimRuntime.iOS-29-0": [peer, {**peer, "udid": "CREATED"}]}}))
        approved = self.cli("requests", "approve", str(result["request"]))
        self.assertEqual(approved.returncode, 0, approved.stderr)
        registered = json.loads(approved.stdout)
        self.assertEqual((registered["status"], registered["id"]), ("created", "CREATED"))
        self.assertEqual(created.read_text().splitlines(), ["create"])

    def test_existing_device_is_returned_instead_of_a_duplicate(self):
        out = self.request("--name", "Another", "--profile", "pixel_8", "--os", "35")
        self.assertEqual(json.loads(out.stdout), {"status": "exists", "device": "Pixel_8_API_35", "id": "Pixel_8_API_35"})
        self.assertNotIn("create Another", self.log())

    def test_full_pool_leaves_the_request_for_a_human(self):
        self.cli("config", "max_devices_android", "1")
        out = self.request("--name", "Pixel_9_API_36", "--profile", "pixel_9", "--os", "36")
        self.assertEqual(out.returncode, 4)
        req = json.loads(out.stdout)
        self.assertEqual(req["status"], "pending")
        self.assertNotIn("create Pixel_9_API_36", self.log())
        done = json.loads(self.cli("requests", "approve", str(req["request"])).stdout)
        self.assertEqual(done["status"], "created")

    def test_manual_approval_reports_creation_failure_in_json_not_exit_status(self):
        self.assertEqual(self.cli("config", "max_devices_android", "0").returncode, 0)
        pending = self.request("--name", "Broken", "--profile", "unavailable", "--os", "99")
        self.assertEqual(pending.returncode, 4)
        approved = self.cli("requests", "approve", str(json.loads(pending.stdout)["request"]))
        self.assertEqual(approved.returncode, 0, approved.stderr)
        self.assertEqual(json.loads(approved.stdout)["status"], "failed")

    def test_failed_creation_is_recorded_with_the_reason(self):
        out = self.request("--name", "Broken", "--profile", "unavailable", "--os", "99")
        self.assertEqual(json.loads(out.stdout)["status"], "failed")
        self.assertIn("not installed", json.loads(out.stdout)["error"])

    def test_missing_image_suggests_installed_packages_for_the_requested_api(self):
        # Exercise the real Android backend without running an emulator or modifying the host SDK.
        del self.env["DEVLEASE_FAKE_FILE"]
        self.env.update(ANDROID_HOME=str(self.dir / "sdk"), ANDROID_AVD_HOME=str(self.dir / "avds"))
        images = self.dir / "sdk" / "system-images"
        for path in ("android-36/google_apis_ps16k/arm64-v8a", "android-36/default/x86_64",
                     "android-35/other/arm64-v8a"):
            (images / path).mkdir(parents=True)
        out = self.request("--name", "New", "--profile", "pixel_7", "--os", "36")
        self.assertEqual(out.returncode, 1, out.stderr)
        error = json.loads(out.stdout)["error"]
        for tag, abi in (("google_apis_ps16k", "arm64-v8a"), ("default", "x86_64")):
            self.assertIn(f"--image 'system-images;android-36;{tag};{abi}'", error)
        self.assertNotIn("android-35", error)
        self.assertNotIn("sdkmanager", error)
        manager = self.dir / "sdk" / "cmdline-tools/latest/bin/avdmanager"
        manager.parent.mkdir(parents=True)
        manager.write_text("""#!/bin/sh
printf '%s\\n' "$@" > "$ANDROID_HOME/args"
mkdir -p "$ANDROID_AVD_HOME"
touch "$ANDROID_AVD_HOME/New.ini"
""")
        manager.chmod(0o755)
        adb = self.dir / "sdk/platform-tools/adb"
        adb.parent.mkdir()
        adb.write_text("#!/bin/sh\necho 'List of devices attached'\n")
        adb.chmod(0o755)
        image = "system-images;android-36;google_apis_ps16k;arm64-v8a"
        retry = self.request("--name", "New", "--profile", "pixel_7", "--os", "36", "--image", image)
        self.assertEqual(json.loads(retry.stdout)["status"], "created")
        args = (self.dir / "sdk/args").read_text().splitlines()
        self.assertEqual(args[args.index("-k") + 1], image)
        out = self.request("--name", "Another", "--profile", "pixel_7", "--os", "99")
        self.assertIn("sdkmanager", json.loads(out.stdout)["error"])


class Hook(Base):
    def hook(self, command):
        event = json.dumps({"tool_name": "Bash", "tool_input": {"command": command}})
        return self.cli("hook", "pretool", input=event)

    def test_unrelated_commands_do_not_create_a_registry(self):
        for command in ("git status", "devlease service install", "/opt/bin/devlease run -- adb install app"):
            out = self.hook(command)
            self.assertEqual((out.returncode, out.stdout, out.stderr), (0, "", ""), command)
            self.assertFalse(Path(self.env["DEVLEASE_DIR"]).exists(), command)
        self.assertEqual(self.hook("devlease service install && xcrun simctl clone X Y").returncode, 2)

    def test_creating_devices_is_blocked(self):
        for cmd in ("xcrun simctl create X iPhone-17 ios27", "avdmanager create avd -n x -k y",
                    "flutter emulators --create --name x"):
            out = self.hook(cmd)
            self.assertEqual(out.returncode, 2, cmd)
            self.assertIn("devlease", out.stderr)

    def test_creation_denial_explains_the_safe_next_steps(self):
        for cmd in ("xcrun simctl create X Y Z", "xcrun simctl clone X Y",
                    "avdmanager create avd -n x -k y", "flutter emulators --create"):
            with self.subTest(cmd=cmd):
                out = self.hook(cmd)
                self.assertEqual(out.returncode, 2)
                self.assertIn("DIRECT_CREATION_FORBIDDEN", out.stderr)
                self.assertIn("devlease status --json", out.stderr)
                self.assertIn("devlease request-device --help", out.stderr)
                self.assertNotIn("ios|android", out.stderr)
        self.assertEqual(self.cli("request-device", "--help").returncode, 0)
        self.assertEqual(self.log(), [])

    def assert_acquire_hint_works(self, command, kind, native_id):
        blocked = self.hook(command)
        self.assertEqual(blocked.returncode, 2, blocked.stderr)
        self.assertIn("DEVICE_NOT_LEASED", blocked.stderr)
        self.assertIn(kind, blocked.stderr)
        self.assertIn(json.dumps(native_id), blocked.stderr)
        hint = blocked.stderr.split("\nNext: ", 1)[1].rstrip("\n")
        args = shlex.split(hint)
        self.assertEqual(args[:2], ["devlease", "acquire"])
        self.assertIn(f"--device={native_id}", args)
        self.assertIn("--boot", args)
        # Execute the shell quoting with a fake-only CLI shim, not just shlex.split.
        shim = self.dir / "bin"
        shim.mkdir(exist_ok=True)
        exe = shim / "devlease"
        if not exe.exists():
            exe.symlink_to(BINARY)
        out = subprocess.run(["sh", "-c", hint], capture_output=True, text=True,
                             cwd=self.dir, env={**self.env, "PATH": str(shim) + os.pathsep + self.env["PATH"]})
        self.assertEqual(out.returncode, 0, out.stderr)
        lease = json.loads(out.stdout)
        self.assertEqual((lease["kind"], lease["id"]), (kind, native_id))
        self.assertIn(f"boot {native_id}", self.log())
        self.assertEqual(self.cli("release", str(lease["lease"])).returncode, 0)

    def test_unleased_device_hints_use_the_real_platform_and_id(self):
        self.cli("status")
        for command, kind, native_id in (
                ("xcrun simctl boot UDID-PAD", "ios", "UDID-PAD"),
                ("adb -s emulator-5554 shell ls", "android", "Pixel_8_API_35"),
                ("emulator -avd Pixel_8_API_35", "android", "Pixel_8_API_35")):
            with self.subTest(command=command):
                self.assert_acquire_hint_works(command, kind, native_id)

    def test_unsafe_ids_are_quoted_and_leading_dashes_are_valid_arguments(self):
        for native_id in ("-odd", "Пиксель 8", "AVD name's $(touch INJECTED); `touch ALSO_INJECTED`"):
            with self.subTest(native_id=native_id):
                data = {"devices": [{"kind": "android", "native_id": native_id,
                                     "name": native_id, "profile": "phone", "os": "35"}]}
                self.fake.write_text(json.dumps(data))
                # Each name gets a fresh registry, while every backend remains fake.
                self.env["DEVLEASE_DIR"] = str(self.dir / f"state-{len(native_id)}")
                self.cli("status")
                self.assert_acquire_hint_works("adb -s emulator-5554 shell ls", "android", native_id)
                self.assertFalse((self.dir / "INJECTED").exists())
                self.assertFalse((self.dir / "ALSO_INJECTED").exists())

    def test_control_characters_in_device_ids_are_displayed_without_a_shell_hint(self):
        native_id = "name\nwith\tcontrols\x1b"
        self.fake.write_text(json.dumps({"devices": [
            {"kind": "android", "native_id": native_id, "name": native_id, "profile": "phone", "os": "35"}]}))
        self.cli("status")
        out = self.hook("adb -s emulator-5554 shell ls")
        self.assertEqual(out.returncode, 2)
        self.assertIn("DEVICE_NOT_LEASED: android", out.stderr)
        self.assertIn(json.dumps(native_id), out.stderr)
        self.assertNotIn(native_id, out.stderr)
        self.assertNotIn("Next: devlease acquire ", out.stderr)
        self.assertIn("Next: devlease status --json", out.stderr)

    def test_native_id_colliding_with_another_name_does_not_guess_a_lease(self):
        data = json.loads(json.dumps(DEVICES))
        data["devices"].append({"kind": "android", "native_id": "Other_AVD",
                                "name": "Pixel_8_API_35", "profile": "phone", "os": "35"})
        self.fake.write_text(json.dumps(data))
        self.cli("status")
        out = self.hook("adb -s emulator-5554 shell ls")
        self.assertEqual(out.returncode, 2)
        self.assertIn("DEVICE_NOT_LEASED: android", out.stderr)
        self.assertNotIn("Next: devlease acquire ", out.stderr)
        self.assertIn("Next: devlease status --json", out.stderr)

    def test_direct_probe_stops_device_work_and_explains_how_to_retry(self):
        out = self.cli("hook", "probe")
        self.assertEqual(out.returncode, 1)
        self.assertIn("GUARD_NOT_VERIFIED", out.stderr)
        self.assertIn("stop device work", out.stderr.lower())
        self.assertIn("separate tool call", out.stderr)
        self.assertEqual(self.log(), [])

    def test_ambiguous_names_and_multiple_targets_do_not_guess_a_lease(self):
        data = json.loads(json.dumps(DEVICES))
        for device in data["devices"]:
            device["name"] = "shared"
        self.fake.write_text(json.dumps(data))
        self.cli("status")
        for command in ("flutter run -d shared", "flutter test -d UDID-PAD -d UDID-PHONE"):
            with self.subTest(command=command):
                out = self.hook(command)
                self.assertEqual(out.returncode, 2)
                self.assertIn("DEVICE_NOT_LEASED", out.stderr)
                self.assertIn("devlease status --json", out.stderr)
                self.assertNotIn("Next: devlease acquire ", out.stderr)
                self.assertNotIn("ios|android", out.stderr)

    def test_using_an_unleased_pool_device_is_blocked_and_a_leased_one_allowed(self):
        self.cli("status")  # fills the pool
        self.assertEqual(self.hook("xcrun simctl boot UDID-PAD").returncode, 2)
        lease = self.acquire("--profile", "tablet")
        self.assertEqual(self.hook("xcrun simctl boot UDID-PAD").returncode, 0)
        self.assertEqual(self.hook("flutter run -d UDID-PHONE").returncode, 2)
        self.cli("release", str(lease["lease"]))
        self.assertEqual(self.hook("xcrun simctl boot UDID-PAD").returncode, 2)

    def test_same_holder_and_lease_number_do_not_authorize_another_process(self):
        # The short-lived owner exits, but a manual lease must survive until release.
        owner = subprocess.run([sys.executable, "-c",
                                "import subprocess,sys; subprocess.run(sys.argv[1:], check=True)",
                                str(BINARY), "acquire", "--kind", "ios", "--ttl", "5m", "--device", "UDID-PAD"],
                               capture_output=True, text=True, env=self.env, check=True)
        lease = json.loads(owner.stdout)
        self.env["DEVLEASE_LEASE"] = str(lease["lease"])
        for command in ("xcrun simctl boot UDID-PAD", "xcrun simctl shutdown UDID-PAD",
                        "flutter run -d UDID-PAD", 'xcrun simctl boot "iPad Pro 11-inch (M5)"',
                        "timeout 60 /opt/bin/flutter run -d UDID-PAD"):
            with self.subTest(command=command):
                result = self.hook(command)
                self.assertEqual(result.returncode, 2, result.stderr)
                self.assertIn("LEASE_NOT_OWNED", result.stderr)
        self.assertEqual(self.cli("release", str(lease["lease"])).returncode, 0)

    def test_manual_lease_checks_process_birth_and_session(self):
        self.env["ORCA_SESSION_ID"] = "shared-launcher"
        self.env["CLAUDE_SESSION_ID"] = "owner"
        lease = self.acquire("--device", "UDID-PAD")
        command = "xcrun simctl boot UDID-PAD"
        self.assertEqual(self.hook(command).returncode, 0)
        event = json.dumps({"tool_name": "Bash", "session_id": "different",
                            "tool_input": {"command": command}})
        self.assertEqual(self.cli("hook", "pretool", input=event).returncode, 2)
        self.env["CLAUDE_SESSION_ID"] = "different"
        self.assertEqual(self.hook(command).returncode, 2)
        self.env["CLAUDE_SESSION_ID"] = "owner"
        state = json.loads(self.cli("status", "--json").stdout)
        active = next(d["lease"] for d in state["devices"] if d["lease"])
        self.assertEqual(json.loads(active["context"])["session_id"], "shared-launcher")
        self.assertNotIn("owner", json.loads(active["context"]).values())
        self.assertNotIn("hook_owner", active)
        self.assertNotIn("hook_owner", json.loads(self.cli("history", "--json").stdout)[0])
        with contextlib.closing(sqlite3.connect(self.dir / "state/devlease.db")) as db, db:
            db.execute("UPDATE leases SET hook_owner=json_set(hook_owner, '$.start', 'reused') WHERE id=?",
                       (lease["lease"],))
        self.assertEqual(self.hook(command).returncode, 2)

    def test_pid_bound_and_run_owners_must_be_live_ancestors(self):
        command = "xcrun simctl boot UDID-PAD"
        event = json.dumps({"tool_name": "Bash", "tool_input": {"command": command}})
        lease = self.acquire("--device", "UDID-PAD", "--pid", str(os.getpid()))
        self.assertEqual(self.hook(command).returncode, 0)
        self.cli("release", str(lease["lease"]))
        with subprocess.Popen([sys.executable, "-c", "import sys; sys.stdin.read()"],
                              stdin=subprocess.PIPE, env=self.env) as other:
            try:
                self.acquire("--device", "UDID-PAD", "--pid", str(other.pid))
                self.assertEqual(self.hook(command).returncode, 2)
            finally:
                other.stdin.close()
        # A run descendant is authorized without trusting a copied ID.
        result = self.cli("run", "--kind", "ios", "--ttl", "5m", "--device", "UDID-PAD",
                          "--wait", "1s", "--", sys.executable, "-c",
                          "import subprocess,sys; subprocess.run(sys.argv[2:], input=sys.argv[1], text=True, check=True)",
                          event, str(BINARY), "hook", "pretool", timeout=5)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_own_lease_does_not_authorize_an_ambiguous_device_name(self):
        data = json.loads(self.fake.read_text())
        for device in data["devices"]:
            device["name"] = "shared"
        self.fake.write_text(json.dumps(data))
        self.acquire("--device", "UDID-PAD")
        self.assertEqual(self.hook("flutter run -d shared").returncode, 2)
        self.assertEqual(self.hook("flutter run -d UDID-PAD").returncode, 0)

    def test_listing_and_devlease_itself_are_allowed(self):
        self.cli("status")
        for cmd in ("xcrun simctl list devices",
                    "devlease acquire --kind ios --ttl 5m --device UDID-PAD", "ls"):
            self.assertEqual(self.hook(cmd).returncode, 0, cmd)

    def test_package_paths_are_not_tools_and_prefixes_do_not_hide_device_work(self):
        state = self.env["DEVLEASE_DIR"]
        for index, command in enumerate(("go test ./internal/adb", "go test ./internal/ios-deploy",
                        "git add tools/adb", "npm run test -- ./flutter", "echo adb",
                        "bash -c 'go test ./internal/adb'",
                        'go test ./internal/adb -ldflags "-X main.version=$(git describe --tags)"',
                        "DEVLEASE_HOLDER=agent devlease acquire --kind ios --device UDID-PAD --ttl 5m",
                        "env DEVLEASE_HOLDER=agent /opt/bin/devlease acquire --kind ios --device UDID-PAD --ttl 5m")):
            with self.subTest(command=command):
                self.env["DEVLEASE_DIR"] = f"{state}-{index}"
                result = self.hook(command)
                self.assertEqual((result.returncode, result.stderr), (0, ""))
                self.assertFalse(Path(self.env["DEVLEASE_DIR"]).exists())
        self.env["DEVLEASE_DIR"] = state
        self.cli("status")
        for command in ('scrcpy -s emulator-5554', '"$ADB" -s emulator-5554 shell ls',
                        'S=emulator-5554; "$ADB" -s "$S" shell ls',
                        'S=emulator-5554; out="$($ADB -s $S shell wm size)"',
                        'bash -c \'/opt/sdk/flutter run -d UDID-PAD\'',
                        'out="$(/opt/sdk/simctl boot UDID-PAD)"',
                        '/opt/platform-tools/adb -s emulator-5554 shell ls',
                        '/opt/bin/flutter run -d UDID-PAD',
                        'out="$(xcrun simctl boot UDID-PAD)"',
                        'out="$(xcrun simctl boot UDID-PAD)" devlease status',
                        'echo "$(/opt/platform-tools/adb -s emulator-5554 shell ls)"',
                        'env X=1 /opt/bin/adb -s emulator-5554 shell ls',
                        'DEVLEASE_HOLDER=a devlease status && scrcpy -s emulator-5554'):
            with self.subTest(command=command):
                self.assertEqual(self.hook(command).returncode, 2, command)
        self.assertEqual(self.hook("DEVLEASE_HOLDER=a devlease acquire --kind ios --device UDID-PAD --ttl 5m").returncode, 0)

    def test_android_serial_and_avd_name_are_recognised(self):
        self.cli("status")
        self.assertEqual(self.hook("adb -s emulator-5554 shell ls").returncode, 2)
        self.assertEqual(self.hook("emulator -avd Pixel_8_API_35").returncode, 2)

    def test_compound_commands_check_each_neighbour_of_devlease(self):
        self.cli("status")
        run = ("devlease run --kind android --device Pixel_8_API_35 --ttl 5m -- "
               "sh -c 'adb -s \"$DEVLEASE_SERIAL\" shell ls; echo done'")
        for prefix in ("cd /tmp && ", "export ANDROID_HOME=/sdk && ", "pwd\n"):
            self.assertEqual(self.hook(prefix + run).returncode, 0, prefix)
        raw = "adb -s emulator-5554 shell ls"
        for sep in (" && ", " || ", "; ", "\n", " | ", " & "):
            for cmd in (run + sep + raw, raw + sep + run):
                self.assertEqual(self.hook(cmd).returncode, 2, cmd)
        self.assertEqual(self.hook('S=emulator-5554; adb -s "$S" shell ls').returncode, 2)

    def test_mr_description_is_text_but_a_neighbouring_command_is_checked(self):
        text = "Example: `xcrun simctl create X Y Z` and \"flutter emulators --create\""
        mr = "glab mr create --description \"$(cat <<'BODY'\n" + text + "\nBODY\n)\""
        for cmd in (mr, "glab mr create --description '" + text + "'"):
            self.assertEqual(self.hook(cmd).returncode, 0, cmd)
            self.assertEqual(self.hook(cmd + " && xcrun simctl clone X Y").returncode, 2, cmd)
        self.assertEqual(self.hook("bash <<'SCRIPT'\nxcrun simctl create X Y Z\nSCRIPT").returncode, 2)
        self.assertEqual(self.hook('glab mr create --description "$(xcrun simctl clone X Y)"').returncode, 2)

    def test_shell_comments_end_at_newline_and_only_start_at_a_word_boundary(self):
        self.cli("status")
        device_command = "adb -s emulator-5554 shell ls"
        for prefix in ("# ", "devlease status # example; ", "true;# ", "true && # "):
            with self.subTest(prefix=prefix):
                self.assertEqual(self.hook(prefix + device_command).returncode, 0)
                self.assertEqual(self.hook(prefix + "ignored\n" + device_command).returncode, 2)
        for word in ("https://example.org/#docs", "'#'", '"#"', r"\#", r"escaped\ #", "''#"):
            with self.subTest(word=word):
                self.assertEqual(self.hook(f"echo {word}; {device_command}").returncode, 2)

    def test_subshell_inherits_bindings_and_never_changes_its_parent(self):
        self.cli("status")
        use = 'adb -s "$S" shell ls'
        for script, code in (
                (f"S=emulator-5554; ({use})", 2),
                (f"S=emulator-5554; (S=unused; {use})", 0),
                (f"S=emulator-5554; (S=unused); {use}", 2),
                (f"S=unused; (S=emulator-5554; (S=unused); {use})", 2),
                (f"(S=emulator-5554); {use}", 0)):
            with self.subTest(script=script):
                self.assertEqual(self.hook(script).returncode, code)

    def test_only_shell_assignments_persist_between_commands(self):
        self.cli("status")
        for middle, code in (("echo S=unused", 2), ("S=unused true", 2), ("S=unused", 0),
                             ("export S=unused", 0), ("echo 'text S=unused more'", 2)):
            with self.subTest(middle=middle):
                self.assertEqual(self.hook(f'S=emulator-5554; {middle}; adb -s "$S" shell ls').returncode, code)
        self.assertEqual(self.hook('S=emulator-5554; S=unused adb -s "$S" shell ls').returncode, 2)

    def test_variable_assignment_copies_the_current_value(self):
        self.cli("status")
        for value, code in (("emulator-5554", 2), ("$S", 2), ('"${S}"', 2), ("'$S'", 0)):
            with self.subTest(value=value):
                script = f'S=emulator-5554; T={value}; S=unused; adb -s "$T" shell ls'
                self.assertEqual(self.hook(script).returncode, code)

    def test_probe_distinguishes_a_hook_denial_from_direct_execution(self):
        self.acquire("--profile", "tablet", ttl="1s")
        time.sleep(1.1)
        blocked = self.hook("devlease hook probe")
        self.assertEqual(blocked.returncode, 2)
        self.assertIn("probe intercepted", blocked.stderr)
        self.assertIn("GUARD_VERIFIED", blocked.stderr)
        self.assertIn("probe intercepted by the devlease PreToolUse hook", blocked.stderr)
        self.assertIn("expected", blocked.stderr.lower())
        self.assertIn("--boot", blocked.stderr)
        direct = self.cli("hook", "probe")
        self.assertEqual(direct.returncode, 1)
        self.assertIn("probe reached the CLI", direct.stderr)
        self.assertIn("GUARD_NOT_VERIFIED", direct.stderr)
        self.assertIn("stop device work", direct.stderr.lower())
        self.assertEqual(self.log(), [])

    def test_broken_registry_blocks_only_commands_requiring_a_check(self):
        (self.dir / "state").mkdir()
        (self.dir / "state" / "devlease.db").write_text("not a database")
        for command in ("go test ./...", "npm run build", "git push", "git pull", "go install ./...",
                        "test -d build", "npm install", "git status -s", "echo run", "go test ./internal/adb",
                        "go test -tags flutter ./...", "git grep 'flutter run'"):
            out = self.hook(command)
            self.assertEqual((out.returncode, out.stdout, out.stderr), (0, "", ""), command)
        for command in ("xcrun simctl create X Y Z", "go test ./... && xcrun simctl boot UDID-PAD",
                        "npm run build; adb -s emulator-5554 shell ls", "flutter run -d UDID-PAD",
                        "emulator -avd Pixel", "xcodebuild test -destination id=UDID-PAD",
                        "timeout 60 /opt/bin/flutter run -d UDID-PAD",
                        'scrcpy -s emulator-5554', '"$ADB" -s emulator-5554 shell ls',
                        "echo 'test' && devlease status | adb -s emulator-5554 shell ls"):
            out = self.hook(command)
            self.assertEqual(out.returncode, 2, command)
            self.assertIn("REGISTRY_UNAVAILABLE", out.stderr)


class WebFixture(Base):
    def setUp(self):
        super().setUp()
        self.commands = self.dir / "sdk-commands"
        for name in ("xcrun", "adb", "emulator", "avdmanager", "sdkmanager"):
            self.stub(name, f"echo {name} >> {shlex.quote(str(self.commands))}; "
                      "echo 'host device command forbidden in tests' >&2; exit 97")
        self.ps = self.dir / "processes"
        self.ps.write_text("")
        self.stub("ps", 'case "$*" in\n'
                  ' *rss=RSS*) printf "  RSS EXEC                            ARGS\\n";;\n'
                  ' *) cat ' + shlex.quote(str(self.ps)) + ';;\nesac')
        self.stub("sysctl", "echo 65536")
        self.stub("vm_stat", "echo 'Mach Virtual Memory Statistics: (page size of 16384 bytes)'; "
                  "echo 'Pages free: 1.'")
        self.du_log = self.dir / "du-paths"
        self.stub("du", "import os,subprocess,sys\nfrom pathlib import Path\n"
                  "if len(sys.argv)!=3 or sys.argv[1]!='-sk': raise SystemExit(97)\n"
                  "path=Path(sys.argv[2]).resolve()\n"
                  "if not path.is_relative_to(Path(os.environ['HOME']).resolve()): raise SystemExit(97)\n"
                  f"with Path({str(self.du_log)!r}).open('a') as log: log.write(str(path)+'\\n')\n"
                  "raise SystemExit(subprocess.run(['/usr/bin/du',*sys.argv[1:]]).returncode)", python=True)
        self.assertEqual(self.cli("status", "--json").returncode, 0)
        self.assertEqual(self.cli("config", "port", "0").returncode, 0)
        self.server = self.popen("serve", "--port", "0")
        self.addCleanup(self.stop_server)
        deadline = time.monotonic() + 5
        while time.monotonic() < deadline:
            if select.select([self.server.stdout], [], [], max(0, deadline - time.monotonic()))[0]:
                line = self.server.stdout.readline()
                match = re.fullmatch(r"devlease: http://127\.0\.0\.1:(\d+)\n", line)
                if match:
                    self.port = int(match[1])
                    self.assertGreater(self.port, 0)
                    return
                self.fail(f"unexpected serve startup output: {line!r}")
            if self.server.poll() is not None:
                self.fail(f"server exited during startup: {self.server.communicate()}")
        self.fail("serve --port 0 did not report its listening address")

    def stop_server(self):
        # Let the service flush coverage on exit; crash tests still use SIGKILL.
        self.server.terminate()
        try:
            self.server.communicate(timeout=5)
        except subprocess.TimeoutExpired:
            self.server.kill()
            self.server.communicate(timeout=5)
            self.fail("service did not stop after SIGTERM")

    def get(self, path, headers=None):
        req = urllib.request.Request(f"http://127.0.0.1:{self.port}{path}", headers=headers or {})
        with urllib.request.urlopen(req, timeout=2) as r:
            return r.read()

    def post(self, path, body=None, headers=None):
        req = urllib.request.Request(f"http://127.0.0.1:{self.port}{path}", json.dumps(body or {}).encode(),
                                     {"X-Devlease": "1", **(headers or {})}, method="POST")
        try:
            with urllib.request.urlopen(req, timeout=2) as r:
                return r.status, json.loads(r.read())
        except urllib.error.HTTPError as e:
            with e:
                return e.code, json.loads(e.read())


class Web(WebFixture):
    def test_invalid_memory_intervals_keep_the_dashboard_available(self):
        config = Path(self.env["HOME"]) / ".devlease" / "config.yaml"
        config.parent.mkdir(exist_ok=True)
        for value in ("0", "-1", "3.5", "1\nmemory_refresh_seconds: 2"):
            with self.subTest(value=value):
                config.write_text(f"memory_refresh_seconds: {value}\n")
                state = json.loads(self.get("/api/state"))
                self.assertIn("used", state["memory"])
                self.assertIn("device_memory", state)
                self.assertIn("top", state)

    def test_state_polling_neither_reaps_nor_waits_for_a_registry_writer(self):
        lease = self.acquire("--device", "UDID-PAD", ttl=".1s")
        time.sleep(.15)
        with contextlib.closing(sqlite3.connect(Path(self.env["DEVLEASE_DIR"]) / "devlease.db")) as con:
            for writing in (False, True):
                if writing:
                    con.execute("BEGIN IMMEDIATE")
                state = json.loads(self.get("/api/state"))
                pad = next(d for d in state["devices"] if d["native_id"] == "UDID-PAD")
                self.assertIsNotNone(pad["lease"], "polling must not release an expired lease")
                self.assertEqual(pad["lease"]["id"], lease["lease"])
                self.assertIsNone(pad["lease"]["released_at"])
                self.assertEqual(state["history"], [])
            self.assertEqual(con.execute("SELECT event FROM lease_events").fetchall(), [("acquired",)])
        self.assertEqual(self.log(), [])
        self.assertEqual(self.cli("status", "--json").returncode, 0)
        self.assertEqual(self.log(), ["shutdown UDID-PAD"])

    def test_approval_recovers_registration_without_creating_the_avd_twice(self):
        self.cli("config", "max_devices_android", "1")
        pending = self.cli("request-device", "--kind", "android", "--name", "New", "--profile", "new",
                           "--os", "38", "--reason", "test")
        path = f"/api/requests/{json.loads(pending.stdout)['request']}/approve"
        self.fake.write_text(json.dumps({**DEVICES, "busy_ports": list(range(5554, 5700, 2))}))
        status, response = self.post(path)
        self.assertEqual((status, response["status"]), (200, "approved"))
        self.assertIn("registration", response["result"])
        self.assertEqual(self.post(path)[1]["status"], "approved")
        contents = json.loads(self.fake.read_text())
        contents.pop("busy_ports")
        self.fake.write_text(json.dumps(contents))
        self.assertEqual(self.post(path)[1]["status"], "created")
        self.assertEqual(self.log().count("create New"), 1)
        self.assertEqual(json.loads(self.get("/api/state"))["requests"][0]["status"], "created")

    def test_page_and_state_show_devices_and_holders(self):
        self.assertIn(b"devlease", self.get("/"))
        lease = self.acquire("--profile", "tablet", "--note", "demo")
        state = json.loads(self.get("/api/state"))
        pad = next(d for d in state["devices"] if d["native_id"] == "UDID-PAD")
        self.assertEqual(pad["lease"]["note"], "demo")
        self.assertIn("used", state["memory"])
        self.assertEqual(self.post(f"/api/leases/{lease['lease']}/release")[0], 200)
        state = json.loads(self.get("/api/state"))
        self.assertTrue(all(d["lease"] is None for d in state["devices"]))
        caches = json.loads(self.get("/api/caches"))
        self.assertTrue(any(cache["key"] == "uv" for cache in caches))

    def test_fixture_refuses_host_commands_and_exposes_only_temp_caches(self):
        caches = json.loads(self.get("/api/caches?refresh=1"))
        self.assertTrue(caches)
        self.assertTrue(all(cache["size"] in (0, None) for cache in caches))
        self.assertFalse(self.commands.exists(), "Fake inventory must not invoke SDK tools")
        home = Path(self.env["HOME"]).resolve()
        if self.du_log.exists():
            for path in self.du_log.read_text().splitlines():
                self.assertTrue(Path(path).is_relative_to(home), path)
        self.assertEqual(subprocess.run([str(self.isolation_bin / "du"), "-sk", "/"],
                                       env=self.env, capture_output=True).returncode, 97)
        for name in ("xcrun", "adb", "emulator", "avdmanager", "sdkmanager"):
            self.assertEqual(subprocess.run([str(self.isolation_bin / name), "--fixture-probe"],
                                           env=self.env, capture_output=True).returncode, 97)

    def test_posts_without_the_custom_header_or_with_a_foreign_host_are_refused(self):
        req = urllib.request.Request(f"http://127.0.0.1:{self.port}/api/sync", b"{}", method="POST")
        with self.assertRaises(urllib.error.HTTPError) as e:
            urllib.request.urlopen(req, timeout=2)
        self.assertEqual(e.exception.code, 403)
        e.exception.close()
        self.assertEqual(self.post("/api/sync", headers={"Host": "evil.example"})[0], 403)

    def test_only_whitelisted_caches_can_be_cleaned(self):
        self.assertEqual(self.post("/api/caches/..%2F..%2Fetc/clean")[0], 404)
        self.assertEqual(self.post("/api/caches/not-a-cache/clean")[0], 404)

    def test_cache_clean_removes_contents_and_keeps_the_directory(self):
        target = Path(self.env["HOME"]) / ".cache" / "uv"
        (target / "sub").mkdir(parents=True)
        (target / "sub" / "f").write_text("x" * 5000)
        status, body = self.post("/api/caches/uv/clean")
        self.assertEqual((status, body["status"]), (200, "ok"))
        self.assertTrue(target.is_dir())
        self.assertEqual(list(target.iterdir()), [])

    def test_failed_busy_probe_cannot_authorize_cache_deletion(self):
        target = Path(self.env["HOME"]) / ".cache" / "uv"
        target.mkdir(parents=True)
        sentinel = target / "keep"
        sentinel.write_text("untouched")
        self.stub("ps", "echo '/fixture/uv sync'; exit 1")
        status, body = self.post("/api/caches/uv/clean")
        self.assertNotEqual(status, 200, body)
        self.assertIn("error", body)
        self.assertEqual(sentinel.read_text(), "untouched")

    def test_busy_cache_is_refused_until_forced(self):
        target = Path(self.env["HOME"]) / ".cache" / "uv"
        target.mkdir(parents=True)
        (target / "f").write_text("x")
        self.ps.write_text("/fixture/uv sync\n")
        _, body = self.post("/api/caches/uv/clean")
        self.assertEqual(body["status"], "busy")
        self.assertEqual(body["processes"], ["uv"])
        self.assertTrue((target / "f").exists())
        _, body = self.post("/api/caches/uv/clean", {"force": True})
        self.assertEqual(body["status"], "ok")
        self.assertTrue(target.is_dir())
        self.assertEqual(list(target.iterdir()), [])

    def test_confirmation_from_before_a_short_lease_cannot_remove_the_reinstalled_app(self):
        app = {"id": "com.demo.app", "name": "Demo", "type": "user"}
        data = {"devices": [dict(DEVICES["devices"][0], booted=True)], "apps": {"UDID-PHONE": [app]}}
        self.fake.write_text(json.dumps(data))
        self.assertEqual(self.post("/api/sync")[0], 200)
        device = json.loads(self.get("/api/state"))["devices"][0]
        path = f"/api/devices/{device['id']}"
        listed = self.post(path + "/apps")[1]
        confirmed = {"app_id": app["id"], "confirm": True}
        self.assertEqual(self.post(path + "/uninstall", confirmed)[0], 400)
        lease = self.acquire("--device", "UDID-PHONE")
        app["name"] = "Replacement"
        self.fake.write_text(json.dumps(data))
        self.assertEqual(self.cli("release", str(lease["lease"]), "--keep-booted").returncode, 0)
        for generation in (listed["generation"], None, True):
            with self.subTest(generation=generation):
                status, _ = self.post(path + "/uninstall", dict(confirmed, generation=generation))
                self.assertEqual(status, 400)
        fresh = self.post(path + "/apps")[1]
        self.assertEqual(fresh["apps"][0]["name"], "Replacement")
        self.assertEqual(self.post(path + "/uninstall", dict(confirmed, generation=fresh["generation"]))[0], 200)
        self.assertEqual(self.post(path + "/apps")[1]["apps"], [])

    def test_device_controls_api_preserves_leases_and_requires_confirmation(self):
        apps = [{"id": "com.demo.app", "name": "Demo", "type": "user"},
                {"id": "com.demo.system", "type": "system"}, {"id": "com.demo.unknown"}]
        data = {"devices": DEVICES["devices"], "apps": {"UDID-PHONE": apps, "Pixel_8_API_35": apps}}
        self.fake.write_text(json.dumps(data))
        self.assertEqual(self.post("/api/sync")[0], 200)
        for native_id in ("UDID-PHONE", "Pixel_8_API_35"):
            device = next(d for d in json.loads(self.get("/api/state"))["devices"] if d["native_id"] == native_id)
            path = f"/api/devices/{device['id']}"
            self.assertEqual(self.post(path + "/apps")[0], 400)
            self.assertEqual(self.post(path + "/start")[0], 200)
            state = next(d for d in json.loads(self.get("/api/state"))["devices"] if d["id"] == device["id"])
            self.assertIsNone(state["lease"])
            self.assertEqual(state["runtime"]["state"], "running")
            listed = self.post(path + "/apps")[1]
            self.assertEqual(listed["apps"][0]["id"], "com.demo.app")
            removal = {"app_id": "com.demo.app", "confirm": True, "generation": listed["generation"]}
            for confirm in (None, False, "true", 1):
                self.assertEqual(self.post(path + "/uninstall", dict(removal, confirm=confirm))[0], 400)
            for app_id in ("com.demo.system", "com.demo.unknown", "com.demo.missing", "com.demo;bad"):
                self.assertNotEqual(self.post(path + "/uninstall", dict(removal, app_id=app_id))[0], 200)
            status, body = self.post(path + "/uninstall", removal)
            self.assertEqual((status, body["status"]), (200, "ok"))
            self.assertNotIn("com.demo.app", [a["id"] for a in self.post(path + "/apps")[1]["apps"]])
            self.assertEqual(self.post(path + "/shutdown")[0], 200)
        lease = self.acquire("--device", "UDID-PHONE")
        device = next(d for d in json.loads(self.get("/api/state"))["devices"] if d["native_id"] == "UDID-PHONE")
        for action in ("start", "shutdown", "apps", "uninstall"):
            self.assertEqual(self.post(f"/api/devices/{device['id']}/{action}",
                                       {"lease": lease["lease"], "holder": "test", "confirm": True,
                                        "app_id": "com.demo.app", "generation": lease["lease"]})[0], 400)
        self.assertIsNone(next(d for d in json.loads(self.get("/api/state"))["devices"]
                               if d["id"] == device["id"])["lease"]["released_at"])

    def test_device_controls_api_reports_failure_and_unknown_runtime_without_discovering_on_get(self):
        self.assertEqual(self.post("/api/sync")[0], 200)
        device = next(d for d in json.loads(self.get("/api/state"))["devices"] if d["native_id"] == "UDID-PHONE")
        path = f"/api/devices/{device['id']}"
        self.fake.write_text(json.dumps({**DEVICES, "boot_error": "start failed"}))
        status, body = self.post(path + "/start")
        self.assertEqual(status, 500)
        self.assertIn("start failed", body["error"])
        self.fake.write_text(json.dumps(DEVICES))
        current = next(d for d in json.loads(self.get("/api/state"))["devices"] if d["id"] == device["id"])
        self.assertEqual(current["runtime"]["state"], "unknown")
        self.assertIn("start failed", current["runtime"]["error"])
        self.fake.write_text(json.dumps({**DEVICES, "runtime_error": "discovery failed"}))
        self.assertEqual(self.post("/api/sync")[0], 500)
        current = next(d for d in json.loads(self.get("/api/state"))["devices"] if d["id"] == device["id"])
        self.assertEqual(current["runtime"]["state"], "unknown")
        req = urllib.request.Request(f"http://127.0.0.1:{self.port}{path}/start", b"{}", method="POST")
        with self.assertRaises(urllib.error.HTTPError) as error:
            urllib.request.urlopen(req)
        self.assertEqual(error.exception.code, 403)
        error.exception.close()
        self.assertEqual(self.post(path + "/start", headers={"Host": "foreign.example"})[0], 403)

    def test_request_approval_through_the_page(self):
        self.cli("config", "max_devices_android", "1")
        req = json.loads(self.cli("request-device", "--kind", "android", "--name", "P9", "--profile", "pixel_9",
                                  "--os", "36", "--reason", "x").stdout)
        status, body = self.post(f"/api/requests/{req['request']}/approve")
        self.assertEqual((status, body["status"]), (200, "created"))


if __name__ == "__main__":
    unittest.main()
