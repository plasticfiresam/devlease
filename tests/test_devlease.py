"""Run the real CLI, hook and web service against a fake device list in a temp directory."""
import contextlib
import json
import os
import shlex
import signal
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import unittest
import urllib.error
import urllib.request
from pathlib import Path
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[1]
DEVICES = {"devices": [
    {"kind": "ios", "native_id": "UDID-PHONE", "name": "iPhone 17", "profile": "phone", "os": "27.0"},
    {"kind": "ios", "native_id": "UDID-PAD", "name": "iPad Pro 11-inch (M5)", "profile": "tablet", "os": "27.0"},
    {"kind": "ios", "native_id": "UDID-OLD", "name": "iPhone 17 Old", "profile": "phone", "os": "26.5"},
    {"kind": "android", "native_id": "Pixel_8_API_35", "name": "Pixel_8_API_35", "profile": "phone", "os": "35"},
]}


class Base(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dir = Path(self.tmp.name)
        (self.dir / "home").mkdir()
        self.fake = self.dir / "fake.json"
        self.fake.write_text(json.dumps(DEVICES))
        isolation_bin = self.dir / "isolation-bin"
        isolation_bin.mkdir()
        for name in ("xcrun", "adb", "emulator", "avdmanager"):
            executable = isolation_bin / name
            executable.write_text("#!/bin/sh\nprintf 'host device command forbidden in tests\\n' >&2\nexit 97\n")
            executable.chmod(0o755)
        self.env = {"PATH": str(isolation_bin) + os.pathsep + os.defpath, "HOME": str(self.dir / "home"),
                    "ANDROID_HOME": str(self.dir / "sdk"), "ANDROID_SDK_ROOT": str(self.dir / "sdk"),
                    "ANDROID_AVD_HOME": str(self.dir / "avds"),
                    "DEVLEASE_DIR": str(self.dir / "state"), "DEVLEASE_FAKE_FILE": str(self.fake),
                    "PYTHONPATH": str(ROOT / "src"), "DEVLEASE_HOLDER": "test"}

    def tearDown(self):
        self.tmp.cleanup()

    def cli(self, *args, **kw):
        return subprocess.run([sys.executable, "-m", "devlease", *args], capture_output=True, text=True,
                              env=self.env, **kw)

    def popen(self, *args):
        return subprocess.Popen([sys.executable, "-m", "devlease", *args], stdout=subprocess.PIPE,
                                stderr=subprocess.PIPE, text=True, env=self.env)

    def acquire(self, *extra, ttl="5m"):
        out = self.cli("acquire", "--kind", "ios", "--ttl", ttl, *extra)
        self.assertEqual(out.returncode, 0, out.stderr)
        return json.loads(out.stdout)

    def log(self):
        p = self.fake.with_suffix(".log")
        return p.read_text().splitlines() if p.exists() else []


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
        self.enterContext(patch.dict(os.environ, self.env, clear=True))
        from devlease import db, pool
        with contextlib.closing(db.connect()) as con:
            row = con.execute("SELECT id FROM devices WHERE native_id='UDID-PHONE'").fetchone()
            with pool.device_lock(row["id"]):
                self.cli("release", str(lease["lease"]))
            self.assertIn("cleanup", self.cli("apps", "list", *args, "--json").stderr)
        other = ("--kind", "ios", "--device", "UDID-PAD")
        data["apps_error"] = "inventory failed"
        self.fake.write_text(json.dumps(data))
        out = self.cli("apps", "list", *other, "--json")
        self.assertEqual(out.returncode, 1)
        self.assertIn("inventory failed", out.stderr)

    def test_runtime_state_is_separate_cached_and_expires_without_device_calls(self):
        self.fixture_apps()
        self.enterContext(patch.dict(os.environ, self.env, clear=True))
        from devlease import backends, controls, db, pool
        with contextlib.closing(db.connect()) as con:
            controls.refresh(con, "ios")
            initial = pool.state(con)
            phone = next(d for d in initial["devices"] if d["native_id"] == "UDID-PHONE")
            self.assertEqual(phone["runtime"]["state"], "running")
            self.assertIsNone(phone["lease"])
            with patch.object(backends.Fake, "list_devices", side_effect=AssertionError("GET must not discover")), \
                    patch("time.time", return_value=initial["now"] + 91):
                self.assertEqual(pool.state(con)["devices"][0]["runtime"]["state"], "unknown")
            data = json.loads(self.fake.read_text())
            data["runtime_error"] = "adb unavailable"
            self.fake.write_text(json.dumps(data))
            with self.assertRaisesRegex(backends.BackendError, "unavailable"):
                controls.refresh(con, "ios")
            self.assertTrue(all(d["runtime"]["state"] == "unknown" for d in pool.state(con)["devices"]))

    def test_app_checks_publish_power_even_when_removal_is_refused_or_device_stopped(self):
        self.fixture_apps()
        self.enterContext(patch.dict(os.environ, self.env, clear=True))
        from devlease import backends, controls, db, pool
        with contextlib.closing(db.connect()) as con:
            device = controls.exact_device(con, "ios", "UDID-PHONE")
            def power():
                return next(d["runtime"]["state"] for d in pool.state(con)["devices"] if d["id"] == device)
            controls.operate(con, device, "apps")
            self.assertEqual(power(), "running")
            with self.assertRaises(backends.BackendError):
                controls.operate(con, device, "uninstall", app_id="com.example.system", confirm=True)
            self.assertEqual(power(), "running")
            self.fake.write_text(json.dumps(DEVICES))
            with self.assertRaisesRegex(pool.BadRequest, "running"):
                controls.operate(con, device, "apps")
            self.assertEqual(power(), "off")

    def test_delayed_scan_cannot_undo_a_more_recent_shutdown(self):
        self.fixture_apps()
        self.enterContext(patch.dict(os.environ, self.env, clear=True))
        from devlease import controls, db, pool
        with contextlib.closing(db.connect()) as con:
            controls.refresh(con, "ios")
            device = controls.exact_device(con, "ios", "UDID-PHONE")
            observed_at = time.time()
            controls.operate(con, device, "shutdown")
            controls.record(con, "ios", {"UDID-PHONE": {"state": "running"},
                                         "UDID-PAD": {"state": "off"}}, checked_at=observed_at)
            powers = {d["native_id"]: d["runtime"]["state"] for d in pool.state(con)["devices"]}
            self.assertEqual(powers["UDID-PHONE"], "off")
            self.assertEqual(powers["UDID-PAD"], "off")

    def test_short_lease_changes_inventory_generation_only_for_its_device(self):
        self.fixture_apps()
        self.enterContext(patch.dict(os.environ, self.env, clear=True))
        from devlease import controls, db, pool
        with contextlib.closing(db.connect()) as con:
            controls.refresh(con, "ios")
            def generations():
                return {d["native_id"]: d["last_lease_id"] for d in pool.state(con)["devices"]}
            before = generations()
            lease = self.acquire("--device", "UDID-PHONE")
            self.assertEqual(self.cli("release", str(lease["lease"]), "--keep-booted").returncode, 0)
            self.assertEqual(generations(), {**before, "UDID-PHONE": lease["lease"]})

    def test_bad_idle_policy_does_not_invalidate_service_observations(self):
        self.fixture_apps()
        self.enterContext(patch.dict(os.environ, self.env, clear=True))
        from devlease import db, pool, server
        config = Path.home() / ".devlease" / "config.yaml"
        config.parent.mkdir()
        config.write_text("idle_shutdown_minutes: invalid\n")
        stop = threading.Event()
        with patch.object(stop, "wait", side_effect=lambda delay: stop.set()):
            server._rescan(stop)
        with contextlib.closing(db.connect()) as con:
            devices = pool.state(con)["devices"]
        self.assertEqual([d["runtime"]["state"] for d in devices], ["running"] * 4)
        self.assertEqual(self.log(), [])

    def test_disabled_idle_shutdown_still_refreshes_runtime(self):
        self.fixture_apps()
        self.enterContext(patch.dict(os.environ, self.env, clear=True))
        from devlease import db, idle, pool
        config = Path.home() / ".devlease" / "config.yaml"
        config.parent.mkdir()
        config.write_text("idle_shutdown_minutes: 0\n")
        with contextlib.closing(db.connect()) as con:
            for kind in ("ios", "android"):
                idle.Monitor().scan(con, kind)
            devices = pool.state(con)["devices"]
        self.assertEqual(len(devices), 4)
        self.assertTrue(all(d["runtime"]["state"] == "running" for d in devices))
        self.assertEqual(self.log(), [])

    def test_manual_reboot_restarts_normal_idle_observation(self):
        self.fixture_apps()
        self.enterContext(patch.dict(os.environ, self.env, clear=True))
        from devlease import controls, db, idle
        with contextlib.closing(db.connect()) as con:
            monitor = idle.Monitor()
            with patch("time.monotonic", return_value=0):
                monitor.scan(con, "ios")
            device_id = controls.exact_device(con, "ios", "UDID-PHONE")
            controls.operate(con, device_id, "shutdown")
            controls.operate(con, device_id, "start")
            with patch("time.monotonic", return_value=3601):
                monitor.scan(con, "ios")
            self.assertEqual(self.log().count("shutdown UDID-PHONE"), 1)
            with patch("time.monotonic", return_value=7202):
                monitor.scan(con, "ios")
            self.assertEqual(self.log().count("shutdown UDID-PHONE"), 2)

    def test_manual_start_leaves_free_and_shutdown_refuses_busy_lock_or_lease(self):
        self.enterContext(patch.dict(os.environ, self.env, clear=True))
        from devlease import controls, db, pool
        with contextlib.closing(db.connect()) as con:
            for kind, native_id in (("ios", "UDID-PHONE"), ("android", "Pixel_8_API_35")):
                device_id = controls.exact_device(con, kind, native_id)
                with pool.device_lock(device_id):
                    with self.assertRaisesRegex(pool.BadRequest, "busy"):
                        controls.operate(con, device_id, "start")
                controls.operate(con, device_id, "start")
                state = next(d for d in pool.state(con)["devices"] if d["id"] == device_id)
                self.assertIsNone(state["lease"])
                self.assertEqual(state["runtime"]["state"], "running")
                controls.operate(con, device_id, "shutdown")
                state = next(d for d in pool.state(con)["devices"] if d["id"] == device_id)
                self.assertEqual(state["runtime"]["state"], "off")
            lease = self.acquire("--device", "UDID-PHONE")
            phone = controls.exact_device(con, "ios", "UDID-PHONE")
            with self.assertRaisesRegex(pool.BadRequest, "leased"):
                controls.operate(con, phone, "start")
            self.assertIsNone(pool.lease_view(con, lease["lease"])["released_at"])


class DeviceControlTools(Base):
    def setUp(self):
        super().setUp()
        self.env.pop("DEVLEASE_FAKE_FILE")
        self.enterContext(patch.dict(os.environ, self.env, clear=True))
        from devlease import backends
        self.backend = backends
        self.enterContext(patch.object(backends, "sdk_tool", return_value="adb"))

    def test_ios_names_types_openstep_conversion_and_uninstall_target(self):
        import plistlib
        apps = {"com.demo.app": {"ApplicationType": "User", "CFBundleDisplayName": "Demo"},
                "com.apple.settings": {"ApplicationType": "System"},
                "com.demo.unknown": {}}
        commands = []
        def tool(command, **kwargs):
            commands.append(command)
            if command[:2] == ["plutil", "-convert"]:
                self.assertEqual(kwargs["input"], "{ OpenStep plist; }")
                output = plistlib.dumps(apps).decode()
            elif command[2] == "listapps":
                output = "{ OpenStep plist; }"
            else:
                self.assertEqual(command, ["xcrun", "simctl", "uninstall", "EXACT-UDID", "com.demo.app"])
                output = ""
            return subprocess.CompletedProcess(command, 0, output, "")
        with patch("subprocess.run", side_effect=tool):
            ios = self.backend.IOS()
            target = {"native_id": "EXACT-UDID"}
            listed = ios.list_apps(target)
            self.assertIn({"id": "com.demo.app", "name": "Demo", "type": "user"}, listed)
            for app in ("com.apple.settings", "com.demo.unknown", "com.demo.missing", "com.demo.app;bad"):
                with self.assertRaises(self.backend.BackendError):
                    ios.uninstall_app(target, app)
            ios.uninstall_app(target, "com.demo.app")
        self.assertEqual(sum(cmd[2] == "uninstall" for cmd in commands if cmd[0] == "xcrun"), 1)

    def test_ios_binary_plist_and_runtime_transitions(self):
        import plistlib
        from devlease import controls
        apps = {"com.demo.app": {"ApplicationType": "User", "CFBundleName": "Demo"}}
        def tool(command, **kwargs):
            if command[2] == "listapps":
                self.assertFalse(kwargs["text"])
                output = plistlib.dumps(apps, fmt=plistlib.FMT_BINARY)
            else:
                data = {"devices": {"com.apple.CoreSimulator.SimRuntime.iOS-27-0": [
                    {"udid": "PHONE", "name": "Phone", "state": state}]}}
                output = json.dumps(data)
            return subprocess.CompletedProcess(command, 0, output, b"" if isinstance(output, bytes) else "")
        with patch("subprocess.run", side_effect=tool):
            ios = self.backend.IOS()
            self.assertEqual(ios.list_apps({"native_id": "PHONE"})[0]["name"], "Demo")
            for state, expected in (("Booted", "running"), ("Shutdown", "off"), ("Booting", "unknown")):
                self.assertEqual(controls.observe(ios, ios.list_devices())["PHONE"]["state"], expected)

    def test_android_observed_port_identity_types_and_uninstall_failure(self):
        from devlease import controls
        commands = []
        identity = "Pixel"
        uninstall = "Success"
        def tool(command, **kwargs):
            commands.append(command)
            if command == ["adb", "devices"]:
                output = "List of devices attached\nemulator-5566\tdevice\nemulator-5558\toffline\nphysical\tdevice\n"
            elif command == ["adb", "devices", "-l"]:
                output = "List of devices attached\nemulator-5566 device product:sdk transport_id:78\n"
            elif command == ["adb", "-s", "emulator-5566", "emu", "avd", "name"]:
                output = identity + "\nOK\n"
            else:
                self.assertEqual(command[:3], ["adb", "-t", "78"])
                if command[3:] == ["uninstall", "com.demo.app"]:
                    output = uninstall
                else:
                    flags = command[3:]
                    self.assertEqual(flags[:4], ["shell", "pm", "list", "packages"])
                    output = {"-s": "package:com.android.settings\npackage:com.updated.system\n",
                              "-3": "package:com.demo.app\npackage:com.updated.system\n",
                              "packages": "package:com.demo.app\npackage:com.android.settings\n"
                                          "package:com.demo.unknown\npackage:com.updated.system\n"}[flags[-1]]
            return subprocess.CompletedProcess(command, 0, output, "")
        android = self.backend.Android()
        with patch("subprocess.run", side_effect=tool):
            observation = controls.observe(android, [{"native_id": "Pixel"}, {"native_id": "Other"}])
            self.assertEqual(observation["Pixel"]["port"], 5566)
            self.assertEqual(observation["Other"]["state"], "unknown")
            target = {"native_id": "Pixel", "port": 5566}
            listed = android.list_apps(target)
            self.assertEqual({a["id"]: a["type"] for a in listed},
                             {"com.demo.app": "user", "com.android.settings": "system",
                              "com.demo.unknown": "unknown", "com.updated.system": "system"})
            for app in ("com.android.settings", "com.updated.system", "com.demo.unknown", "com.demo.absent"):
                with self.assertRaises(self.backend.BackendError):
                    android.uninstall_app(target, app)
            android.uninstall_app(target, "com.demo.app")
            uninstall = "Failure [DELETE_FAILED_INTERNAL_ERROR]"
            with self.assertRaisesRegex(self.backend.BackendError, "DELETE_FAILED"):
                android.uninstall_app(target, "com.demo.app")
            identity = "Recycled_AVD"
            before = len(commands)
            with self.assertRaisesRegex(self.backend.BackendError, "expected AVD"):
                android.uninstall_app(target, "com.demo.app")
            self.assertFalse(any("uninstall" in c or "shell" in c for c in commands[before:]))

    def test_android_replaced_transport_during_identity_check_refuses_app_access(self):
        transports = iter((78, 79))
        def tool(command, **kwargs):
            if command == ["adb", "devices", "-l"]:
                output = f"List of devices attached\nemulator-5566 device transport_id:{next(transports)}\n"
            else:
                self.assertEqual(command, ["adb", "-s", "emulator-5566", "emu", "avd", "name"])
                output = "Pixel\nOK\n"
            return subprocess.CompletedProcess(command, 0, output, "")
        with patch("subprocess.run", side_effect=tool):
            with self.assertRaisesRegex(self.backend.BackendError, "transport"):
                self.backend.Android().uninstall_app({"native_id": "Pixel", "port": 5566}, "com.demo.app")

    def test_ios_power_commands_are_exact_and_inherit_the_device_lock(self):
        from devlease import controls, db, pool
        commands = []
        with contextlib.closing(db.connect()) as con:
            power = "Shutdown"
            def tool(command, **kwargs):
                nonlocal power
                self.assertFalse(con.in_transaction)
                if command[2] == "list":
                    output = json.dumps({"devices": {"com.apple.CoreSimulator.SimRuntime.iOS-27-0": [
                        {"udid": "EXACT-UDID", "name": "Phone", "state": power}]}})
                    return subprocess.CompletedProcess(command, 0, output, "")
                commands.append(command)
                self.assertEqual(len(kwargs["pass_fds"]), 1)
                with pool.device_lock(device_id) as other:
                    self.assertIsNone(other)
                power = "Shutdown" if command[2] == "shutdown" else "Booted"
                return subprocess.CompletedProcess(command, 0, "", "")
            with patch("subprocess.run", side_effect=tool):
                device_id = controls.exact_device(con, "ios", "EXACT-UDID")
                controls.operate(con, device_id, "start")
                controls.operate(con, device_id, "shutdown")
        self.assertEqual(commands, [["xcrun", "simctl", "boot", "EXACT-UDID"],
                                    ["xcrun", "simctl", "bootstatus", "EXACT-UDID", "-b"],
                                    ["xcrun", "simctl", "shutdown", "EXACT-UDID"]])

    def test_android_app_timeout_keeps_both_avd_and_observed_port_locked(self):
        from devlease import controls, db, pool
        avds = Path(self.env["ANDROID_AVD_HOME"])
        avds.mkdir()
        for name in ("Other", "Pixel"):
            (avds / f"{name}.ini").touch()
        child = None
        with contextlib.closing(db.connect()) as con:
            with db.tx(con):
                for name, port in (("Pixel", 5554), ("Other", 5556)):
                    con.execute("INSERT INTO devices(kind,native_id,name,profile,os,port) VALUES(?,?,?,?,?,?)",
                                ("android", name, name, "phone", "35", port))
            rows = {r["native_id"]: dict(r) for r in con.execute("SELECT * FROM devices")}
            def tool(command, **kwargs):
                nonlocal child
                self.assertFalse(con.in_transaction, "external calls must not hold SQLite")
                if command == ["adb", "devices"]:
                    output = "List of devices attached\nemulator-5556\tdevice\n"
                elif command == ["adb", "devices", "-l"]:
                    output = "List of devices attached\nemulator-5556 device transport_id:19\n"
                elif command[3:] == ["emu", "avd", "name"]:
                    output = "Pixel\nOK\n"
                else:
                    self.assertEqual(command[1:3], ["-t", "19"])
                    self.assertEqual(command[3:], ["shell", "pm", "list", "packages"])
                    self.assertEqual(len(kwargs["pass_fds"]), 2)
                    child = subprocess.Popen([sys.executable, "-c", "import sys; sys.stdin.read()"],
                                             stdin=subprocess.PIPE, pass_fds=kwargs["pass_fds"])
                    raise subprocess.TimeoutExpired(command, 20)
                return subprocess.CompletedProcess(command, 0, output, "")
            try:
                with patch("subprocess.run", side_effect=tool):
                    with self.assertRaisesRegex(self.backend.BackendError, "timed out"):
                        controls.operate(con, rows["Pixel"]["id"], "apps")
                for row in rows.values():
                    with pool.device_lock(row["id"]) as fd:
                        self.assertIsNone(fd)
            finally:
                if child:
                    child.communicate(timeout=3)

    def test_lease_acquired_during_discovery_prevents_the_device_operation(self):
        from devlease import controls, db, pool
        with contextlib.closing(db.connect()) as con:
            with db.tx(con):
                device_id = con.execute(
                    "INSERT INTO devices(kind,native_id,name,profile,os) VALUES('ios','PHONE','Phone','phone','27')"
                ).lastrowid
            lease = None
            def tool(command, **kwargs):
                nonlocal lease
                self.assertEqual(command[2:4], ["list", "devices"])
                self.assertFalse(con.in_transaction)
                lease, _, _ = pool.attempt(con, None, pool.Spec("ios", device="PHONE"), 60, "other", None, "")
                data = {"devices": {"com.apple.CoreSimulator.SimRuntime.iOS-27-0": [
                    {"udid": "PHONE", "name": "Phone", "state": "Booted"}]}}
                return subprocess.CompletedProcess(command, 0, json.dumps(data), "")
            with patch("subprocess.run", side_effect=tool):
                with self.assertRaisesRegex(pool.BadRequest, "leased"):
                    controls.operate(con, device_id, "shutdown")
            self.assertIsNone(pool.lease_view(con, lease["lease"])["released_at"])

    def test_failed_locked_discovery_invalidates_the_previous_runtime_observation(self):
        from devlease import controls, db, pool
        with contextlib.closing(db.connect()) as con:
            with db.tx(con):
                device_id = con.execute(
                    "INSERT INTO devices(kind,native_id,name,profile,os) VALUES('ios','PHONE','Phone','phone','27')"
                ).lastrowid
            controls.record(con, "ios", {"PHONE": {"state": "running", "port": None}})
            calls = 0
            def tool(command, **kwargs):
                nonlocal calls
                calls += 1
                self.assertEqual(command[2:4], ["list", "devices"])
                if calls == 2:
                    return subprocess.CompletedProcess(command, 1, "", "discovery failed")
                data = {"devices": {"com.apple.CoreSimulator.SimRuntime.iOS-27-0": [
                    {"udid": "PHONE", "name": "Phone", "state": "Booted"}]}}
                return subprocess.CompletedProcess(command, 0, json.dumps(data), "")
            with patch("subprocess.run", side_effect=tool):
                with self.assertRaisesRegex(self.backend.BackendError, "discovery failed"):
                    controls.operate(con, device_id, "apps")
            self.assertEqual(pool.state(con)["devices"][0]["runtime"]["state"], "unknown")

    def test_android_offline_or_failed_discovery_never_means_off(self):
        from devlease import controls
        android = self.backend.Android()
        for output in ("List of devices attached\nemulator-5554\toffline\n",
                       "List of devices attached\nemulator-5554\tdevice\n"):
            def tool(command, **kwargs):
                if command == ["adb", "devices"]:
                    return subprocess.CompletedProcess(command, 0, output, "")
                return subprocess.CompletedProcess(command, 1, "", "console unavailable")
            with patch("subprocess.run", side_effect=tool):
                self.assertEqual(controls.observe(android, [{"native_id": "Pixel"}])["Pixel"]["state"], "unknown")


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
        code = ("from devlease import backends, cli\n"
                "def interrupt(*args): raise KeyboardInterrupt\n"
                "backends.Fake.verify_assignment = interrupt\n"
                "raise SystemExit(cli.main(['acquire', '--kind', 'android', '--ttl', '5m']))")
        result = subprocess.run([sys.executable, "-c", code], env=self.env, capture_output=True, text=True)
        self.assertEqual(result.returncode, 130, result.stderr)
        self.assertEqual(self.log(), [])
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
        code = (
            "import sys,time;from pathlib import Path;from devlease import backends;"
            "from devlease.cli import main\n"
            "original=backends.Fake.shutdown\n"
            "def shutdown(self, device, **kw):\n"
            f" Path({str(started)!r}).touch()\n"
            " deadline=time.monotonic()+8\n"
            f" while not Path({str(resume)!r}).exists() and time.monotonic()<deadline: time.sleep(.02)\n"
            " return original(self,device,**kw)\n"
            "backends.Fake.shutdown=shutdown\n"
            "raise SystemExit(main(sys.argv[1:]))\n"
        )
        process = subprocess.Popen([sys.executable, "-c", code, *args], env=self.env,
                                   stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        self.addCleanup(self.stop_process, process)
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
        nested = [sys.executable, "-m", "devlease", "run", "--kind", "ios", "--profile", "tablet",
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

    def test_service_shuts_down_only_booted_unleased_devices_after_one_hour(self):
        self.fake.write_text(json.dumps({"devices": [
            dict(d, booted=d["native_id"] != "UDID-OLD", running_port=5554 if d["kind"] == "android" else None)
            for d in DEVICES["devices"]]}))
        self.assertEqual(self.cli("config", "max_ttl", "7200").returncode, 0)
        self.acquire("--device", "UDID-PAD", ttl="7200s")
        # Advance the service clock between discovery passes without opening the dashboard.
        code = """
import os, threading, time
from pathlib import Path
from devlease.server import serve

log = Path(os.environ["DEVLEASE_FAKE_FILE"]).with_suffix(".log")
wait = threading.Event.wait
start = time.time()
elapsed = 0
time.time = lambda: start + elapsed
time.monotonic = lambda: elapsed
def advance(self, timeout=None):
    global elapsed
    if timeout is None or timeout < 30:
        return wait(self, timeout)
    if elapsed <= 3600 and log.exists():
        os._exit(2)
    if elapsed > 3600:
        os._exit(0)
    elapsed += 60
    return False
threading.Event.wait = advance
serve(0)
"""
        service = subprocess.run([sys.executable, "-c", code], env=self.env,
                                 capture_output=True, text=True, timeout=5)
        self.assertEqual(service.returncode, 0, service.stderr)
        self.assertCountEqual(self.log(), ["shutdown UDID-PHONE", "shutdown Pixel_8_API_35"])

    def test_service_reaps_expired_leases_without_http_requests(self):
        self.acquire("--device", "UDID-PAD", ttl=".1s")
        # A local registry must start maintenance even when reverse DNS is unavailable.
        code = ("from unittest.mock import patch\n"
                "from devlease.server import serve\n"
                "with patch('socket.getfqdn', side_effect=OSError('resolver unavailable')):\n"
                "    serve(0)")
        service = subprocess.Popen([sys.executable, "-c", code], env=self.env,
                                   stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        self.addCleanup(self.stop_process, service)
        self.wait_file(self.fake.with_suffix(".log"), service, timeout=6)
        self.assertEqual(self.log(), ["shutdown UDID-PAD"])
        self.assertEqual(self.rows()[0]["end_reason"], "expired")

    def test_cleanup_backoff_is_shared_across_cli_processes_and_increases_after_failure(self):
        lease = self.acquire("--device", "UDID-PAD")
        start = time.time()
        code = (
            "import sys,time;from devlease import backends;from devlease.cli import main\n"
            "time.time=lambda:float(sys.argv[1])\n"
            "def fail(*a,**kw): raise backends.BackendError('unavailable')\n"
            "backends.Fake.shutdown=fail\nraise SystemExit(main(sys.argv[2:]))")

        def call(offset, *args):
            return subprocess.run([sys.executable, "-c", code, str(start + offset), *args],
                                  env=self.env, capture_output=True, text=True, timeout=3)

        self.assertEqual(call(0, "release", str(lease["lease"])).returncode, 1)
        for offset, attempted in ((1, False), (5, True), (11, False), (15, True), (35, True),
                                  (75, True), (155, True), (315, True), (614, False), (615, True)):
            status = call(offset, "status", "--json")
            self.assertEqual(status.returncode, 0, status.stderr)
            self.assertEqual("CLEANUP_PENDING" in status.stderr, attempted, offset)
            pad = next(d for d in json.loads(status.stdout)["devices"] if d["native_id"] == "UDID-PAD")
            self.assertTrue(pad["lease"]["cleanup_pending"])
        self.assertEqual(self.cli("release", str(lease["lease"])).returncode, 0)
        self.assertEqual(self.log(), ["shutdown UDID-PAD"])
        sources = [r["source"] for r in self.rows("lease_events") if r["event"].startswith("cleanup-")]
        self.assertEqual(sources, ["release"] + ["status"] * 7 + ["release"])

    def test_run_finalizer_does_not_repeat_a_failed_concurrent_release(self):
        lease = self.acquire("--device", "UDID-PAD")
        code = (
            "from devlease import backends, pool, db\n"
            "def fail(*a, **kw): raise backends.BackendError('shutdown failed')\n"
            "backends.Fake.shutdown=fail\n"
            "con=db.connect()\n"
            f"pool.release(con, {lease['lease']}, source='web')\n"
            f"pool.release(con, {lease['lease']}, source='run')\n")
        result = subprocess.run([sys.executable, "-c", code], env=self.env, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr.count("CLEANUP_PENDING"), 1)
        self.assertTrue(self.rows()[0]["cleanup_pending"])
        self.assertEqual(self.cli("release", str(lease["lease"])).returncode, 0)

    def test_failed_cleanup_is_visible_and_retry_does_not_shutdown_a_new_lease(self):
        first = self.acquire("--device", "UDID-PAD", "--boot")
        code = ("import sys;from devlease import backends;from devlease.cli import main\n"
                "def fail(*a,**kw): raise backends.BackendError('fake shutdown unavailable')\n"
                "backends.Fake.shutdown=fail\nraise SystemExit(main(sys.argv[1:]))")
        failed = subprocess.run([sys.executable, "-c", code, "release", str(first["lease"])],
                                env=self.env, capture_output=True, text=True, timeout=3)
        self.assertEqual(failed.returncode, 1, failed.stderr)
        self.assertIn("CLEANUP_PENDING", failed.stderr)
        self.assertIn(f"devlease release {first['lease']}", failed.stderr)
        self.assertTrue(json.loads(failed.stdout)["cleanup_pending"])
        # Another process must respect the previous failure's backoff and its own --wait.
        waiting = subprocess.run([sys.executable, "-c", code, "acquire", "--kind", "ios", "--device",
                                  "UDID-PAD", "--ttl", "5m", "--wait", ".2s", "--boot"], env=self.env,
                                 capture_output=True, text=True, timeout=3)
        self.assertEqual(waiting.returncode, 75, waiting.stderr)
        self.assertNotIn("fake shutdown unavailable", waiting.stderr)
        self.assertEqual([r["event"] for r in self.rows("lease_events")].count("cleanup-failed"), 1)
        self.assertEqual(self.rows("waiters"), [])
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
        nested = [sys.executable, "-m", "devlease", "run", "--kind", "ios", "--device", "UDID-PAD",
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
        nested = [sys.executable, "-m", "devlease", "run", "--kind", "ios", "--device", "UDID-PAD",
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
            commands.append([sys.executable, "-m", "devlease", "run",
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
        backend_code = (
            "import os,time;from pathlib import Path;"
            f"Path({str(started)!r}).write_text(str(os.getpid()))\n"
            "deadline=time.monotonic()+8\n"
            f"while not Path({str(resume)!r}).exists() and time.monotonic()<deadline: time.sleep(.02)\n"
            f"with open({str(self.fake.with_suffix('.log'))!r},'a') as log: log.write('shutdown UDID-PAD\\n')\n"
        )
        code = ("import subprocess,sys;from devlease import backends;from devlease.cli import main\n"
                "def shutdown(self, device, *, lock_fds=(), **kw):\n"
                f" p=subprocess.Popen([sys.executable,'-c',{backend_code!r}],pass_fds=lock_fds)\n"
                " p.wait()\nbackends.Fake.shutdown=shutdown\nraise SystemExit(main(sys.argv[1:]))")
        cleaner = subprocess.Popen([sys.executable, "-c", code, "release", str(lease["lease"])], env=self.env,
                                   stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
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

    def test_unknown_birth_observation_does_not_shutdown_a_live_lease(self):
        lease = self.acquire("--device", "UDID-PAD", "--pid", str(os.getpid()), "--boot")
        shim = self.dir / "bin"
        shim.mkdir()
        (shim / "ps").write_text("#!/bin/sh\nexit 1\n")
        (shim / "ps").chmod(0o755)
        self.env["PATH"] = str(shim) + os.pathsep + self.env.get("PATH", "")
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
            self.assertIn("REGISTRY_UNAVAILABLE", hook.stderr)
            self.assertIn("ordinary commands remain allowed", hook.stderr)
            self.assertLess(time.monotonic() - start, 1)
            acquire = self.cli("run", "--kind", "ios", "--ttl", "5m", "--wait", "0s", "--",
                               sys.executable, "-c", "print('started')", timeout=2)
            self.assertEqual(acquire.returncode, 1)
            self.assertIn("REGISTRY_UNAVAILABLE", acquire.stderr)
            self.assertNotIn("Traceback", acquire.stderr)
            self.assertEqual(acquire.stdout, "")
        self.assertEqual(self.rows(), [])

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
        code = ("import sys,time;from pathlib import Path;from devlease import backends;from devlease.cli import main\n"
                "original=backends.Fake.boot\n"
                "def boot(self,device,**kw):\n"
                f" Path({str(started)!r}).touch()\n deadline=time.monotonic()+5\n"
                f" while not Path({str(resume)!r}).exists() and time.monotonic()<deadline: time.sleep(.02)\n"
                " return original(self,device,**kw)\nbackends.Fake.boot=boot\n"
                "raise SystemExit(main(sys.argv[1:]))")
        owner = subprocess.Popen([sys.executable, "-c", code, "acquire", "--kind", "ios", "--device", "UDID-PAD",
                                  "--ttl", "5m", "--boot"], env=self.env,
                                 stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        self.addCleanup(self.stop_process, owner)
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
                                  ("printf 'backend down\\n' >&2; exit 1", False),
                                  ("exec sleep 60", False))):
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
                    cls = "IOS" if kind == "ios" else "Android"
                    code = ("import sys;from devlease import backends;from devlease.cli import main\n"
                            f"backend=backends.{cls}();original=backend.shutdown\n"
                            "def shutdown(device,**kw):\n kw['timeout']=2\n return original(device,**kw)\n"
                            "backend.shutdown=shutdown;backends.get=lambda kind: backend\n"
                            "raise SystemExit(main(sys.argv[1:]))")
                    released = subprocess.run([sys.executable, "-c", code, "release", str(lease["lease"])],
                                              env=self.env, capture_output=True, text=True, timeout=5)
                    self.assertEqual(released.returncode, 0 if success else 1, released.stderr)
                    self.assertEqual(json.loads(released.stdout)["cleanup_pending"], not success)
                    if body == "exec sleep 60":
                        self.assertIn("timed out", released.stderr)
                    elif not success:
                        self.assertIn("backend down", released.stderr)
                    # Still verify that the normal fake backend can recover a failed shutdown.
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

    def test_android_kill_acknowledgement_is_not_shutdown_confirmation(self):
        sdk = self.dir / "sdk" / "platform-tools"
        sdk.mkdir(parents=True)
        adb = sdk / "adb"
        adb.write_text("""#!/bin/sh
if [ "$4" = avd ]; then echo Pixel_8_API_35; fi
if [ "$3" = get-state ]; then
  if [ "$SLOW_STATE" = 1 ]; then exec sleep 5; fi
  echo device
fi
exit 0
""")
        adb.chmod(0o755)
        self.env["ANDROID_HOME"] = str(sdk.parent)
        lease = json.loads(self.cli("acquire", "--kind", "android", "--ttl", "5m").stdout)
        code = ("import sys;from devlease import backends;from devlease.cli import main\n"
                "backend=backends.Android();original=backend.shutdown\n"
                "def shutdown(device,**kw):\n kw['timeout']=.5\n return original(device,**kw)\n"
                "backend.shutdown=shutdown;backends.get=lambda kind: backend\n"
                "raise SystemExit(main(sys.argv[1:]))")
        for slow in ("0", "1"):
            with self.subTest(slow_state=slow):
                out = subprocess.run([sys.executable, "-c", code, "release", str(lease["lease"])],
                                     env={**self.env, "SLOW_STATE": slow}, capture_output=True, text=True, timeout=2)
                self.assertEqual(out.returncode, 1, out.stderr)
                self.assertIn("emulator-5554 did not shut down within 0.5s", out.stderr)
                self.assertTrue(json.loads(out.stdout)["cleanup_pending"])

    def test_android_boot_timeout_reports_failure_and_stops_its_own_startup_process(self):
        # Both SDK executables are fixtures; no host SDK or real device is accessed.
        self.cli("status", "--json")
        sdk = self.dir / "sdk"
        emulator, adb = sdk / "emulator" / "emulator", sdk / "platform-tools" / "adb"
        pid_file = self.dir / "startup-pid"
        for executable, body in ((emulator, f"printf '%s' \"$$\" > {shlex.quote(str(pid_file))}\nexec sleep 60"),
                                  (adb, "exec sleep 60")):
            executable.parent.mkdir(parents=True, exist_ok=True)
            executable.write_text(f"#!/bin/sh\n{body}\n")
            executable.chmod(0o755)
        self.env["ANDROID_HOME"] = str(sdk)
        code = ("import sys;from devlease import backends;from devlease.cli import main\n"
                "backend=backends.Android();original=backend.boot\n"
                # Leave time for the startup observer and emulator fixture to write the PID on busy hosts.
                "def boot(device,**kw):\n kw['timeout']=2\n return original(device,**kw)\n"
                "backend.boot=boot;backend.shutdown=backends.Fake('android').shutdown\n"
                "backends.get=lambda kind: backend\nraise SystemExit(main(sys.argv[1:]))")
        try:
            out = subprocess.run([sys.executable, "-c", code, "run", "--kind", "android", "--ttl", "5m", "--boot",
                                  "--", sys.executable, "-c", "print('started')"],
                                 env=self.env, capture_output=True, text=True, timeout=6)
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
        self.cli("status", "--json")
        sdk = self.dir / "sdk"
        marker = self.dir / "unexpected-emulator"
        for suffix, body in (("emulator/emulator", f"touch {shlex.quote(str(marker))}; exit 1"),
                             ("platform-tools/adb", 'if [ "$4" = avd ]; then echo Pixel_8_API_35; else echo 1; fi')):
            executable = sdk / suffix
            executable.parent.mkdir(parents=True, exist_ok=True)
            executable.write_text(f"#!/bin/sh\n{body}\n")
            executable.chmod(0o755)
        self.env["ANDROID_HOME"] = str(sdk)
        code = ("import sys;from devlease import backends;from devlease.cli import main;"
                "backend=backends.Android();backend.shutdown=backends.Fake('android').shutdown;"
                "backends.get=lambda kind: backend;raise SystemExit(main(sys.argv[1:]))")
        out = subprocess.run([sys.executable, "-c", code, "run", "--kind", "android", "--ttl", "5m", "--boot",
                              "--", sys.executable, "-c", "print('started')"],
                             env=self.env, capture_output=True, text=True, timeout=3)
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
        self.cli("status", "--json")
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
        code = ("import sys;from devlease import backends;from devlease.cli import main;"
                "backend=backends.Android();backend.list_devices=backends.Fake('android').list_devices;"
                "backends.get=lambda kind: backend;raise SystemExit(main(sys.argv[1:]))")
        args = (["acquire", "--kind", "android", "--ttl", "5m", "--boot"] if manual else
                ["run", "--kind", "android", "--ttl", "5m", "--boot", "--",
                 sys.executable, "-c", "print('unexpected command')"])
        owner = subprocess.Popen([sys.executable, "-c", code, *args],
                                 env=self.env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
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
            released = subprocess.run([sys.executable, "-c", code, "release", str(self.rows()[0]["id"])],
                                      env=self.env, capture_output=True, text=True, timeout=3)
            self.assertIn(released.returncode, (0, 1), released.stderr)
        acquired = subprocess.run([sys.executable, "-c", code, "acquire", "--kind", "android", "--ttl", "5m",
                                   "--wait", "2s"], env=self.env, capture_output=True, text=True, timeout=4)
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
        self.cli("status", "--json")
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
                       "if sys.argv[3:]==['emu','avd','name'] and ready.exists(): print('Pixel_8_API_35'); sys.exit(0)\n"
                       "if sys.argv[3:5]==['emu','kill']:\n"
                       " try: os.kill(int(ready.read_text()),signal.SIGTERM)\n"
                       " except ProcessLookupError: pass\n"
                       "elif sys.argv[3]=='shell' and ready.exists(): print('1'); sys.exit(0)\n"
                       "print(\"error: device 'emulator-5554' not found\",file=sys.stderr)\nsys.exit(1)\n")
        for executable in (emulator, adb):
            executable.chmod(0o755)
        self.env["ANDROID_HOME"] = str(sdk)
        code = ("import sys;from devlease import backends;from devlease.cli import main;"
                "backend=backends.Android();backend.list_devices=backends.Fake('android').list_devices;"
                "backends.get=lambda kind: backend;raise SystemExit(main(sys.argv[1:]))")
        def cli(*args):
            return subprocess.run([sys.executable, "-c", code, *args], env=self.env,
                                  capture_output=True, text=True, timeout=4)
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

    def test_owner_crash_before_the_launch_gate_never_starts_the_command(self):
        started, unexpected = self.dir / "gate-ready", self.dir / "unexpected-command"
        code = ("import sys,time;from pathlib import Path;from devlease import backends;from devlease.cli import main\n"
                "def start(self):\n"
                f" Path({str(started)!r}).touch()\n time.sleep(60)\n"
                "backends.OwnedProcess.start=start\nraise SystemExit(main(sys.argv[1:]))")
        owner = subprocess.Popen([sys.executable, "-c", code, "run", "--kind", "ios", "--device", "UDID-PAD",
                                  "--ttl", "5m", "--", sys.executable, "-c",
                                  f"from pathlib import Path;Path({str(unexpected)!r}).touch()"],
                                 env=self.env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        self.addCleanup(self.stop_process, owner)
        self.wait_file(started, owner)
        owner.kill()
        owner.communicate(timeout=3)
        self.acquire("--device", "UDID-PAD", "--wait", "2s")
        self.assertFalse(unexpected.exists())
        self.assertEqual(list(Path(self.env["DEVLEASE_DIR"]).glob("process-*")), [])

    def test_owner_crash_before_publishing_the_group_never_starts_the_command(self):
        started, unexpected = self.dir / "publish-ready", self.dir / "unexpected-command"
        code = ("import sys,time;from pathlib import Path;from devlease.cli import main\n"
                "original=Path.write_text\n"
                "def write(self,data,*a,**kw):\n"
                " if self.name.startswith('process-') and 'pgid' in data:\n"
                f"  Path({str(started)!r}).touch()\n  time.sleep(60)\n"
                " return original(self,data,*a,**kw)\nPath.write_text=write\n"
                "raise SystemExit(main(sys.argv[1:]))")
        owner = subprocess.Popen([sys.executable, "-c", code, "run", "--kind", "ios", "--device", "UDID-PAD",
                                  "--ttl", "5m", "--", sys.executable, "-c",
                                  f"from pathlib import Path;Path({str(unexpected)!r}).touch()"],
                                 env=self.env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        self.addCleanup(self.stop_process, owner)
        self.wait_file(started, owner)
        owner.kill()
        owner.communicate(timeout=3)
        self.acquire("--device", "UDID-PAD", "--wait", "2s")
        self.assertFalse(unexpected.exists())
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

    def test_missing_ownership_token_does_not_authorize_killing_a_live_group(self):
        lease = self.acquire("--device", "UDID-PAD", "--boot")
        # This is our own fixture group, deliberately lacking the protocol's token.
        other = subprocess.Popen([sys.executable, "-c", "import time;time.sleep(60)"], start_new_session=True)
        self.addCleanup(self.stop_process, other)
        device_id = self.rows()[0]["device_id"]
        record = Path(self.env["DEVLEASE_DIR"]) / f"process-{device_id}-unconfirmed.json"
        record.write_text(json.dumps({"pgid": other.pid}))
        refused = self.cli("release", str(lease["lease"]), timeout=3)
        self.assertEqual(refused.returncode, 1, refused.stderr)
        self.assertIn("token is unavailable", refused.stderr)
        self.assertIsNone(other.poll(), "unknown ownership must not authorize group termination")
        self.assertEqual(self.log(), ["boot UDID-PAD"])
        blocked = self.cli("acquire", "--kind", "ios", "--device", "UDID-PAD", "--ttl", "5m",
                           "--wait", ".2s", timeout=2)
        self.assertEqual(blocked.returncode, 75, blocked.stderr)
        other.terminate()
        other.communicate(timeout=2)
        self.assertEqual(self.cli("release", str(lease["lease"])).returncode, 0)
        self.assertEqual(self.log(), ["boot UDID-PAD", "shutdown UDID-PAD"])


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

    def test_exact_cutoff_across_batches_preserves_recent_activity(self):
        self.cli("config")
        now = 2_000_000_000
        cutoff = now - 14 * 86400
        with self.database() as con:
            con.execute("INSERT INTO devices(id,kind,native_id,name,profile) VALUES(1,'ios','test','test','phone')")
            con.executemany("INSERT INTO leases(id,device_id,holder,acquired_at,expires_at,released_at) "
                            "VALUES(?,1,'holder',1,2,?)", ((i, cutoff) for i in range(1, 206)))
            con.execute("UPDATE leases SET released_at=? WHERE id=2", (cutoff + .01,))
            con.execute("INSERT INTO lease_events(lease_id,at,event) VALUES(100,?,'cleanup-completed')", (now,))
            con.execute("INSERT INTO lease_runs(lease_id,borrowed,context,created_at,finished_at) "
                        "VALUES(201,0,'{}',1,?)", (now,))
            con.commit()
        code = (f"import time; time.time=lambda:{now}; from devlease.cli import main; "
                "raise SystemExit(main(['db','prune']))")
        result = subprocess.run([sys.executable, "-c", code], env=self.env, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout)["leases"], 202)
        with self.database() as con:
            self.assertEqual(con.execute("SELECT id FROM leases ORDER BY id").fetchall(), [(2,), (100,), (201,)])

    def test_failed_prune_is_retried_on_the_next_pass(self):
        from devlease import retention
        self.cli("config")
        with self.database() as con, patch.dict(os.environ, self.env):
            con.execute("INSERT INTO requests(kind,name,profile,os,holder,reason,status,created_at,decided_at) "
                        "VALUES('ios','old','phone','27','test','reason','rejected',1,2)")
            con.execute("CREATE TRIGGER fail_delete BEFORE DELETE ON requests "
                        "BEGIN SELECT RAISE(ABORT, 'busy'); END")
            con.commit()
            with self.assertRaisesRegex(sqlite3.IntegrityError, "busy"):
                retention.prune_if_due(con)
            con.execute("DROP TRIGGER fail_delete")
            retention.prune_if_due(con)
            self.assertEqual(con.execute("SELECT COUNT(*) FROM requests").fetchone()[0], 0)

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
    def test_history_snapshot_allows_release_between_reads_and_checks_pid_afterwards(self):
        lease = self.acquire("--device", "UDID-PAD", "--pid", str(os.getpid()))
        # A trace callback pauses the reader exactly before its second table read.
        # The writer must finish while that reader still holds its WAL snapshot.
        code = (
            "import subprocess,sys;from devlease import cli,pool\n"
            "original=cli.connect;connections=[];releases=[]\n"
            "def connect():\n"
            " con=original();connections.append(con)\n"
            " def trace(sql):\n"
            "  if sql.startswith('SELECT * FROM lease_runs') and not releases:\n"
            f"   result=subprocess.run([sys.executable,'-m','devlease','release','{lease['lease']}',"
            "'--keep-booted'],capture_output=True,text=True,timeout=5)\n"
            "   releases.append(result)\n"
            " con.set_trace_callback(trace)\n"
            " return con\n"
            "cli.connect=connect;original_alive=pool.alive\n"
            "def alive(*args,**kw):\n"
            " assert not connections[0].in_transaction,'PID checked inside read snapshot'\n"
            " return original_alive(*args,**kw)\n"
            "pool.alive=alive\n"
            "try:\n"
            " result=cli.main(['history','--json'])\n"
            " assert len(releases)==1,'concurrent release was not triggered'\n"
            " assert releases[0].returncode==0,releases[0].stderr\n"
            " raise SystemExit(result)\n"
            "finally:\n"
            " for con in connections:con.close()\n")
        out = subprocess.run([sys.executable, "-c", code], env=self.env,
                             capture_output=True, text=True, timeout=10)
        self.assertEqual(out.returncode, 0, out.stderr)
        record = json.loads(out.stdout)[0]
        self.assertIsNone(record["released_at"])
        self.assertIsNone(record["end_reason"])
        self.assertEqual([e["event"] for e in record["events"]], ["acquired"])
        current = self.history()[0]
        self.assertIsNotNone(current["released_at"])
        self.assertEqual(current["end_reason"], "released")
        self.assertEqual([e["event"] for e in current["events"]], ["acquired", "released"])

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
        nested = [sys.executable, "-m", "devlease", "run", "--kind", "ios", "--ttl", "2s", "--",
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
        code = ("import sys;from devlease import backends;from devlease.cli import main;"
                "backends.Fake.shutdown=lambda *a,**kw:(_ for _ in ()).throw("
                "backends.BackendError('PRIVATE-BACKEND-OUTPUT'));raise SystemExit(main(sys.argv[1:]))")
        out = subprocess.run([sys.executable, "-c", code, "release", str(manual["lease"])],
                             env=self.env, capture_output=True, text=True)
        self.assertEqual(out.returncode, 1, out.stderr)
        record = self.history()[0]
        self.assertTrue(record["cleanup_pending"])
        self.assertEqual(record["events"][-1]["event"], "cleanup-failed")
        self.assertNotIn("PRIVATE-BACKEND-OUTPUT", json.dumps(record))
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
        code = ("import sys;from devlease import backends;from devlease.cli import main;"
                "backends.Fake.boot=lambda *a,**kw:(_ for _ in ()).throw("
                "backends.BackendError('PRIVATE-BOOT-OUTPUT'));raise SystemExit(main(sys.argv[1:]))")
        for action in ("acquire", "run"):
            args = [action, "--kind", "ios", "--ttl", "3s", "--boot"]
            if action == "run":
                args += ["--", sys.executable, "-c", "raise SystemExit(99)"]
            out = subprocess.run([sys.executable, "-c", code, *args], env=self.env,
                                 capture_output=True, text=True)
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
        from devlease import backends, db, pool
        with patch.dict(os.environ, self.env), contextlib.closing(db.connect()) as con:
            peer = {**DEVICES["devices"][0], "name": "Twin", "native_id": "OTHER"}
            def create(*args):
                self.fake.write_text(json.dumps({"devices": [peer]}))
                return "CREATED"
            with patch.object(backends.Fake, "create", side_effect=create):
                result = pool.request_device(con, "ios", "Twin", "New model", "29", "test", "reason")
            self.assertEqual(result["status"], "approved")
            self.fake.write_text(json.dumps({"devices": [peer, {**peer, "native_id": "CREATED"}]}))
            registered = pool.decide(con, result["request"], approve=True)
            self.assertEqual((registered["status"], registered["id"]), ("created", "CREATED"))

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
        return subprocess.run([sys.executable, "-m", "devlease", "hook", "pretool"], input=event,
                              capture_output=True, text=True, env=self.env)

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
        exe.write_text(f"#!{sys.executable}\nfrom devlease.cli import main\nraise SystemExit(main())\n")
        exe.chmod(0o755)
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

    def test_listing_shutting_down_and_devlease_itself_are_allowed(self):
        self.cli("status")
        for cmd in ("xcrun simctl list devices", "xcrun simctl shutdown UDID-PAD",
                    "devlease acquire --kind ios --ttl 5m --device UDID-PAD", "ls"):
            self.assertEqual(self.hook(cmd).returncode, 0, cmd)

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

    def test_broken_registry_lets_commands_through(self):
        (self.dir / "state").mkdir()
        (self.dir / "state" / "devlease.db").write_text("not a database")
        self.assertEqual(self.hook("xcrun simctl create X Y Z").returncode, 0)


class IdleShutdown(Base):
    def setUp(self):
        super().setUp()
        self.enterContext(patch.dict(os.environ, self.env, clear=True))
        from devlease import db, idle
        self.con = self.enterContext(contextlib.closing(db.connect()))
        self.monitor = idle.Monitor()
        self.config = Path.home() / ".devlease" / "config.yaml"
        self.config.parent.mkdir()

    def scan(self, elapsed, kind="ios"):
        with patch("time.monotonic", return_value=elapsed):
            self.monitor.scan(self.con, kind)

    def test_short_lease_between_scans_restarts_idle_time_and_config_is_reloaded(self):
        self.fake.write_text(json.dumps({"devices": [dict(DEVICES["devices"][0], booted=True)]}))
        self.scan(0)
        lease = self.acquire("--device", "UDID-PHONE")
        self.assertEqual(self.cli("release", str(lease["lease"]), "--keep-booted").returncode, 0)
        self.scan(60)
        self.config.write_text("# one minute\nidle_shutdown_minutes: 1  # reload\nmemory_refresh_seconds: 30\n")
        self.scan(120)
        self.assertEqual(self.log(), [])
        self.scan(121)
        self.scan(300)
        self.assertEqual(self.log(), ["shutdown UDID-PHONE"])

    def test_disabled_or_invalid_config_does_not_authorize_shutdown(self):
        lease = self.acquire("--device", "UDID-PHONE", "--boot")
        self.assertEqual(self.cli("release", str(lease["lease"]), "--keep-booted").returncode, 0)
        self.scan(0)
        self.config.write_text("idle_shutdown_minutes: 0\n")
        self.scan(4000)
        for value in ("-1", "true", "1.5", "1\nidle_shutdown_minutes: 2"):
            self.config.write_text(f"idle_shutdown_minutes: {value}\n")
            with self.assertRaisesRegex(ValueError, "config.yaml"):
                self.scan(5000)
        self.config.unlink()
        self.scan(6000)
        self.assertEqual(self.log(), ["boot UDID-PHONE"])
        self.scan(9601)
        self.assertEqual(self.log(), ["boot UDID-PHONE", "shutdown UDID-PHONE"])

    def test_invalid_memory_setting_does_not_disable_idle_shutdown(self):
        self.fake.write_text(json.dumps({"devices": [dict(DEVICES["devices"][0], booted=True)]}))
        self.config.write_text("memory_refresh_seconds: invalid\nidle_shutdown_minutes: 1\n")
        self.scan(0)
        self.scan(61)
        self.assertEqual(self.log(), ["shutdown UDID-PHONE"])

    def test_pending_cleanup_and_busy_device_lock_prevent_idle_shutdown(self):
        from devlease import pool
        self.fake.write_text(json.dumps({"devices": [dict(d, booted=True) for d in DEVICES["devices"][:2]]}))
        self.scan(0)
        lease = self.acquire("--device", "UDID-PAD")
        devices = {d["native_id"]: d["id"] for d in pool.state(self.con)["devices"]}
        with pool.device_lock(devices["UDID-PAD"]):
            result = self.cli("release", str(lease["lease"]))
            self.assertTrue(json.loads(result.stdout)["cleanup_pending"])
        self.scan(60)
        with pool.device_lock(devices["UDID-PHONE"]):
            self.scan(4000)
        self.assertEqual(self.log(), [])
        self.scan(4060)
        self.assertEqual(self.log(), ["shutdown UDID-PHONE"])

    def test_simctl_boot_state_resets_idle_timer(self):
        del os.environ["DEVLEASE_FAKE_FILE"]
        stopped = []
        def simctl(cmd, **kwargs):
            if cmd[2] == "shutdown":
                stopped.append(cmd[3])
                return subprocess.CompletedProcess(cmd, 0, "", "")
            self.assertEqual(cmd[2:4], ["list", "devices"])
            data = {"devices": {"com.apple.CoreSimulator.SimRuntime.iOS-18-0": [
                {"udid": "PHONE", "name": "iPhone", "state": state},
                {"udid": "PAD", "name": "iPad", "state": "Shutdown"}]}}
            return subprocess.CompletedProcess(cmd, 0, json.dumps(data), "")
        with patch("subprocess.run", side_effect=simctl):
            for elapsed, state in ((0, "Booted"), (3601, "Shutdown"), (3700, "Booted"), (7300, "Booted")):
                self.scan(elapsed)
            self.assertEqual(stopped, [])
            self.scan(7301)
            self.assertEqual(stopped, ["PHONE"])

    def test_delayed_android_kill_blocks_reassignment_of_both_avd_and_port(self):
        from devlease import pool
        pixel = DEVICES["devices"][-1]
        self.fake.write_text(json.dumps({"devices": [pixel, dict(pixel, native_id="Other", name="Other")]}))
        pool.sync(self.con, "android")
        devices = pool.state(self.con)["devices"]
        port = next(d["port"] for d in devices if d["native_id"] == "Other")
        del os.environ["DEVLEASE_FAKE_FILE"]
        avds = Path(self.env["ANDROID_AVD_HOME"])
        avds.mkdir()
        for d in devices:
            (avds / (d["native_id"] + ".ini")).touch()
        def adb(cmd, **kwargs):
            if cmd[1] == "devices":
                output = f"List of devices attached\nemulator-{port}\tdevice\n"
            elif cmd[3:] == ["emu", "avd", "name"]:
                output = pixel["native_id"] + "\nOK\n"
            else:
                self.assertEqual(cmd[3:], ["emu", "kill"])
                # Keep the actual inherited locks alive after the sender exits.
                child = subprocess.Popen([sys.executable, "-c", "import sys; sys.stdin.read()"],
                                         stdin=subprocess.PIPE, pass_fds=kwargs["pass_fds"])
                self.addCleanup(child.communicate, timeout=3)
                raise subprocess.TimeoutExpired(cmd, 30)
            return subprocess.CompletedProcess(cmd, 0, output, "")

        with patch("subprocess.run", side_effect=adb):
            self.scan(0, "android")
            self.scan(3601, "android")
        for device in devices:
            with pool.device_lock(device["id"]) as fd:
                self.assertIsNone(fd, device["native_id"])

    def test_manual_android_port_rechecks_avd_before_kill_and_ignores_non_emulators(self):
        del os.environ["DEVLEASE_FAKE_FILE"]
        avds = Path(self.env["ANDROID_AVD_HOME"])
        avds.mkdir()
        (avds / "Pixel.ini").touch()
        killed = []
        def adb(cmd, **kwargs):
            if cmd[1] == "devices":
                return subprocess.CompletedProcess(cmd, 0, "List of devices attached\nemulator-5566\tdevice\n"
                                                   "emulator-5558\toffline\nphysical\tdevice\n", "")
            self.assertEqual(cmd[1:3], ["-s", "emulator-5566"])
            if cmd[3:] == ["emu", "avd", "name"]:
                return subprocess.CompletedProcess(cmd, 0, next(names) + "\nOK\n", "")
            if cmd[3:] == ["emu", "kill"]:
                killed.append(cmd[2])
                return subprocess.CompletedProcess(cmd, 0, "OK", "")
            self.assertEqual(cmd[3:], ["get-state"])
            return subprocess.CompletedProcess(cmd, 1, "", "error: device 'emulator-5566' not found")
        names = iter(["Pixel", "Pixel", "Other_AVD", "Pixel", "Pixel"])
        with patch("subprocess.run", side_effect=adb):
            self.scan(0, "android")
            self.scan(3601, "android")
            self.assertEqual(killed, [])
            self.scan(3661, "android")
            self.assertEqual(killed, ["emulator-5566"])


class Metrics(Base):
    def test_shared_sample_uses_one_process_list_and_refreshes_disk_less_often(self):
        self.enterContext(patch.dict(os.environ, self.env, clear=True))
        from devlease import system
        udid = "01234567-89AB-CDEF-0123-456789ABCDEF"
        commands = []
        def output(cmd, **kwargs):
            commands.append(cmd[0])
            if cmd[0] == "ps":
                return (b"  RSS EXEC                            ARGS\n"
                        + b"   12 " + "/bin/工具 My Tool".encode().ljust(32) + b"emulator -avd Pixel\n"
                        + b"   18 " + "/bin/工具 My Tool".encode().ljust(32) + b"qemu-system-arm -avd Pixel\n"
                        + b"    7 " + b"/bin/devlease-worker-A".ljust(32) + f"/CoreSimulator/Devices/{udid}/data\n".encode()
                        + b"    9 " + b"/bin/devlease-worker-B".ljust(32) + b"other\n")
            return "65536" if cmd[0] == "sysctl" else "Pages free: 1."
        metrics = system.Metrics()
        with patch.object(system, "_out", side_effect=output), patch.object(system.shutil, "disk_usage") as disk, \
                patch.object(system.time, "monotonic", return_value=100) as clock:
            disk.return_value.total, disk.return_value.free = 1024, 512
            from concurrent.futures import ThreadPoolExecutor
            with ThreadPoolExecutor(4) as threads:
                samples = list(threads.map(lambda _: metrics.sample(), range(8)))
            self.assertEqual(commands.count("ps"), 1)
            first, sampled_at = samples[0]
            self.assertTrue(all(stamp == sampled_at for _, stamp in samples))
            self.assertEqual(first["device_memory"], {"Pixel": 30*1024, udid: 7*1024})
            self.assertEqual(first["top"][0], {"name": "工具 My Tool", "rss": 30*1024})
            self.assertEqual([p["name"] for p in first["top"][1:]], ["devlease-worker-B", "devlease-worker-A"])
            self.assertEqual(first["memory"]["used"], 49152)
            clock.return_value += 6
            metrics.sample()
            self.assertEqual(commands.count("ps"), 2)
            self.assertEqual(disk.call_count, 1)
            clock.return_value += 25
            _, refreshed_at = metrics.sample()
            self.assertEqual(disk.call_count, 2)
            clock.return_value += 31
            disk.return_value.free = 128
            with patch.object(system, "memory", return_value=None), \
                    patch.object(system, "processes", return_value=({"Pixel": 42}, [])):
                partial, stamp = metrics.sample()
            self.assertEqual(stamp, refreshed_at)
            self.assertEqual(partial["device_memory"], {"Pixel": 42})
            self.assertEqual(partial["memory"]["used"], 49152)
            self.assertEqual(partial["memory"]["disk_free"], 128)


class Web(Base):
    def setUp(self):
        super().setUp()
        self.enterContext(patch.dict(os.environ, self.env, clear=True))
        sys.path.insert(0, str(ROOT / "src"))
        self.addCleanup(sys.path.remove, str(ROOT / "src"))
        from devlease import server, system
        self.enterContext(patch.object(system, "memory", return_value={"used": 0, "total": 0}))
        self.enterContext(patch.object(system, "processes", return_value=({}, [])))
        self.enterContext(patch.object(system.shutil, "disk_usage", return_value=system.shutil.disk_usage(self.dir)))
        self.running = self.enterContext(patch.object(system, "running", return_value=[]))
        self.enterContext(patch.object(system, "CACHES", {}))
        self.enterContext(patch.object(system, "_sizes", {}))
        real_out = system._out

        def fixture_out(command, timeout=20):
            if (len(command) != 3 or command[:2] != ["du", "-sk"]
                    or not Path(command[2]).resolve().is_relative_to(self.dir.resolve())):
                raise AssertionError(f"host command forbidden in Web fixture: {command}")
            return real_out(command, timeout=timeout)

        self.enterContext(patch.object(system, "_out", side_effect=fixture_out))
        self.server = server.make_server(0)
        self.port = self.server.server_address[1]
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()
        super().tearDown()

    def get(self, path, headers=None):
        req = urllib.request.Request(f"http://127.0.0.1:{self.port}{path}", headers=headers or {})
        with urllib.request.urlopen(req) as r:
            return r.read()

    def post(self, path, body=None, headers=None):
        req = urllib.request.Request(f"http://127.0.0.1:{self.port}{path}", json.dumps(body or {}).encode(),
                                     {"X-Devlease": "1", **(headers or {})}, method="POST")
        try:
            with urllib.request.urlopen(req) as r:
                return r.status, json.loads(r.read())
        except urllib.error.HTTPError as e:
            with e:
                return e.code, json.loads(e.read())

    def test_memory_refresh_interval_changes_live_without_delaying_disk_or_registry(self):
        from devlease import system
        config = Path.home() / ".devlease" / "config.yaml"
        config.parent.mkdir()
        config.write_text("idle_shutdown_minutes: 90\nmemory_refresh_seconds: 60  # shared across tabs\n")
        def state():
            return json.loads(self.get("/api/state"))

        with patch("time.monotonic", return_value=100) as clock, \
                patch.object(system, "memory", return_value={"total": 1024, "used": 100}) as ram, \
                patch.object(system, "processes", return_value=({"UDID-PAD": 50}, [{"name": "a", "rss": 50}])) as ps, \
                patch.object(system.shutil, "disk_usage") as disk:
            disk.return_value.total, disk.return_value.free = 2048, 1024
            first = state()
            self.acquire("--device", "UDID-PAD")
            ram.return_value = {"total": 1024, "used": 200}
            ps.return_value = {"UDID-PAD": 150}, [{"name": "b", "rss": 150}]
            disk.return_value.free = 512
            clock.return_value = 130
            cached = state()
            self.assertTrue(any(d["lease"] for d in cached["devices"]))
            self.assertEqual(cached["memory"]["disk_free"], 512)
            self.assertEqual(cached["memory"]["used"], 100)
            self.assertEqual(cached["device_memory"], first["device_memory"])
            self.assertEqual(cached["top"], first["top"])
            config.write_text("memory_refresh_seconds: 30\nidle_shutdown_minutes: 90\n")
            fresh = state()
            self.assertEqual(fresh["memory"]["used"], 200)
            self.assertEqual(fresh["device_memory"], {"UDID-PAD": 150})
            self.assertEqual(fresh["top"], [{"name": "b", "rss": 150}])

    def test_invalid_memory_intervals_keep_the_dashboard_available_at_default_rate(self):
        from devlease import system
        config = Path.home() / ".devlease" / "config.yaml"
        config.parent.mkdir()
        with patch("time.monotonic", return_value=100) as clock, \
                patch.object(system, "memory", return_value={"total": 1024, "used": 100}) as ram:
            self.get("/api/state")
            for value in ("0", "-1", "3.5", "1\nmemory_refresh_seconds: 2"):
                with self.subTest(value=value):
                    config.write_text(f"memory_refresh_seconds: {value}\n")
                    before = ram.return_value["used"]
                    ram.return_value = {"total": 1024, "used": before + 1}
                    clock.return_value += 4
                    self.assertEqual(json.loads(self.get("/api/state"))["memory"]["used"], before)
                    clock.return_value += 1
                    self.assertEqual(json.loads(self.get("/api/state"))["memory"]["used"], before + 1)

    def test_first_state_read_on_a_new_registry_does_not_compete_with_a_writer(self):
        # No CLI call has prepared the registry. Hold the first writer across
        # the request so the reader cannot promote the database to WAL itself.
        directory = Path(self.env["DEVLEASE_DIR"])
        directory.mkdir(exist_ok=True)
        with contextlib.closing(sqlite3.connect(directory / "devlease.db")) as writer:
            writer.execute("BEGIN IMMEDIATE")
            state = json.loads(self.get("/api/state"))
            self.assertEqual(state["devices"], [])
            self.assertEqual(state["waiters"], [])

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
        self.assertEqual(json.loads(self.get("/api/caches")), [])

    def test_fixture_refuses_host_commands_and_exposes_only_temp_caches(self):
        from devlease import system
        self.assertEqual(json.loads(self.get("/api/caches?refresh=1")), [])
        for command in (["ps", "-axo", "command="], ["du", "-sk", "/"]):
            with self.assertRaises(AssertionError):
                system._out(command)

    def test_posts_without_the_custom_header_or_with_a_foreign_host_are_refused(self):
        req = urllib.request.Request(f"http://127.0.0.1:{self.port}/api/sync", b"{}", method="POST")
        with self.assertRaises(urllib.error.HTTPError) as e:
            urllib.request.urlopen(req)
        self.assertEqual(e.exception.code, 403)
        e.exception.close()
        self.assertEqual(self.post("/api/sync", headers={"Host": "evil.example"})[0], 403)

    def test_only_whitelisted_caches_can_be_cleaned(self):
        self.assertEqual(self.post("/api/caches/..%2F..%2Fetc/clean")[0], 404)
        self.assertEqual(self.post("/api/caches/not-a-cache/clean")[0], 404)

    def test_cache_clean_removes_contents_and_keeps_the_directory(self):
        from devlease import system
        target = self.dir / "cache"
        (target / "sub").mkdir(parents=True)
        (target / "sub" / "f").write_text("x" * 5000)
        system.CACHES["test"] = {"label": "t", "paths": [target], "busy": [], "note": ""}
        self.addCleanup(system.CACHES.pop, "test")
        status, body = self.post("/api/caches/test/clean")
        self.assertEqual((status, body["status"]), (200, "ok"))
        self.assertTrue(target.is_dir())
        self.assertEqual(list(target.iterdir()), [])

    def test_busy_cache_is_refused_until_forced(self):
        from devlease import system
        self.running.return_value = ["python3"]
        target = self.dir / "cache2"
        target.mkdir()
        (target / "f").write_text("x")
        system.CACHES["busy"] = {"label": "t", "paths": [target], "busy": ["fixture-builder"], "note": ""}
        self.addCleanup(system.CACHES.pop, "busy")
        self.running.return_value = ["fixture-builder"]
        _, body = self.post("/api/caches/busy/clean")
        self.assertEqual(body["status"], "busy")
        self.running.assert_called_with(["fixture-builder"])
        self.assertTrue((target / "f").exists())
        _, body = self.post("/api/caches/busy/clean", {"force": True})
        self.assertEqual(body["status"], "ok")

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
        from devlease import backends
        with patch.object(backends.Fake, "list_devices", side_effect=AssertionError("GET discovery")):
            current = next(d for d in json.loads(self.get("/api/state"))["devices"] if d["id"] == device["id"])
        self.assertEqual(current["runtime"]["state"], "unknown")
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
