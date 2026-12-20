"""Run the real CLI, hook and web service against a fake device list in a temp directory."""
import json
import os
import shlex
import subprocess
import sys
import tempfile
import threading
import time
import unittest
import urllib.error
import urllib.request
from pathlib import Path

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
        self.fake = self.dir / "fake.json"
        self.fake.write_text(json.dumps(DEVICES))
        self.env = {**os.environ, "DEVLEASE_DIR": str(self.dir / "state"), "DEVLEASE_FAKE_FILE": str(self.fake),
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
        manager.write_text("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$ANDROID_HOME/args\"\n")
        manager.chmod(0o755)
        image = "system-images;android-36;google_apis_ps16k;arm64-v8a"
        retry = self.request("--name", "New", "--profile", "pixel_7", "--os", "36", "--image", image)
        self.assertEqual(json.loads(retry.stdout)["status"], "created")
        args = (self.dir / "sdk/args").read_text().splitlines()
        self.assertEqual(args[args.index("-k") + 1], image)
        out = self.request("--name", "New", "--profile", "pixel_7", "--os", "99")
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


class Web(Base):
    def setUp(self):
        super().setUp()
        os.environ.update({k: self.env[k] for k in ("DEVLEASE_DIR", "DEVLEASE_FAKE_FILE")})
        sys.path.insert(0, str(ROOT / "src"))
        from devlease import server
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
            return e.code, json.loads(e.read())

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

    def test_posts_without_the_custom_header_or_with_a_foreign_host_are_refused(self):
        req = urllib.request.Request(f"http://127.0.0.1:{self.port}/api/sync", b"{}", method="POST")
        with self.assertRaises(urllib.error.HTTPError) as e:
            urllib.request.urlopen(req)
        self.assertEqual(e.exception.code, 403)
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
        target = self.dir / "cache2"
        target.mkdir()
        (target / "f").write_text("x")
        system.CACHES["busy"] = {"label": "t", "paths": [target], "busy": ["python3", "Python"], "note": ""}
        self.addCleanup(system.CACHES.pop, "busy")
        _, body = self.post("/api/caches/busy/clean")
        self.assertEqual(body["status"], "busy")
        self.assertTrue((target / "f").exists())
        _, body = self.post("/api/caches/busy/clean", {"force": True})
        self.assertEqual(body["status"], "ok")

    def test_request_approval_through_the_page(self):
        self.cli("config", "max_devices_android", "1")
        req = json.loads(self.cli("request-device", "--kind", "android", "--name", "P9", "--profile", "pixel_9",
                                  "--os", "36", "--reason", "x").stdout)
        status, body = self.post(f"/api/requests/{req['request']}/approve")
        self.assertEqual((status, body["status"]), (200, "created"))


if __name__ == "__main__":
    unittest.main()
