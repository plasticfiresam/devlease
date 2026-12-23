"""Run Community CLI examples without Node, downloads, SDKs or real devices."""
import contextlib
import sqlite3
import unittest
from pathlib import Path
from integration_helpers import MobileFixture, ROOT


class ReactNativeIntegration(MobileFixture):
    examples = ROOT / "examples" / "react-native"
    target = "rn"
    client_name = "react-native"

    def setUp(self):
        super().setUp()
        local = self.project / "node_modules" / ".bin"
        local.mkdir(parents=True)
        (local / "react-native").symlink_to(self.bin / self.client_name)

    def assert_rn(self, command, kind, flag="--device", **env):
        args = (["run-ios", "--udid", "UDID-FLUTTER", "--no-packager"] if kind == "ios" else
                ["run-android", flag, "emulator-5554", "--no-packager"])
        return self.assert_run(command, kind, expected_args=args, **env)

    def assert_no_client_and_released(self):
        self.assertEqual(self.records("CLIENT_TRACE"), [])
        with contextlib.closing(sqlite3.connect(Path(self.env["DEVLEASE_DIR"]) / "devlease.db")) as con:
            rows = con.execute("SELECT id FROM leases").fetchall()
        self.assertTrue(rows)
        for row in rows:
            self.assert_released(row[0])

    def test_examples_run_each_platform_once_with_the_exact_lease_id(self):
        for tool in ("make", "mise"):
            for kind in ("ios", "android"):
                with self.subTest(tool=tool, kind=kind):
                    self.assert_rn(self.command(tool, kind), kind)
                    self.assertEqual(self.records("HELP_TRACE")[-1], [f"run-{kind}", "--help"])

    def test_android_uses_the_installed_cli_legacy_flag_only_when_supported(self):
        for tool in ("make", "mise"):
            with self.subTest(tool=tool):
                self.assert_rn(self.command(tool, "android"), "android", flag="--deviceId",
                               ANDROID_FLAG="--deviceId")

    def test_failures_preserve_the_code_and_release_each_platform(self):
        for tool in ("make", "mise"):
            for kind in ("ios", "android"):
                with self.subTest(tool=tool, kind=kind):
                    result = self.assert_rn(self.command(tool, kind), kind,
                                            expected_code=2 if tool == "make" else 7, CLIENT_EXIT="7")
                    if tool == "make":
                        self.assertIn("Error 7", result.stderr)

    def test_existing_lease_is_refused_before_any_cli_or_device_call(self):
        for tool in ("make", "mise"):
            for kind in ("ios", "android"):
                with self.subTest(tool=tool, kind=kind):
                    out = self.run_command(self.command(tool, kind), DEVLEASE_LEASE="999",
                                           DEVLEASE_SERIAL="outer")
                    self.assertNotEqual(out.returncode, 0)
                    self.assertIn("already inside devlease", out.stderr)
                    self.assertEqual(self.records("EXAMPLE_TRACE"), [])
                    self.assertEqual(self.records("HELP_TRACE"), [])
                    self.assertEqual(self.records("CLIENT_TRACE"), [])

    def test_empty_serial_is_refused_and_released(self):
        for tool in ("make", "mise"):
            for kind in ("ios", "android"):
                with self.subTest(tool=tool, kind=kind):
                    device = "UDID-FLUTTER" if kind == "ios" else "Flutter_Pixel_API_35"
                    out = self.run_command(self.command(tool, kind), fake={"serials": {device: ""}})
                    self.assertNotEqual(out.returncode, 0)
                    self.assertIn("DEVLEASE_SERIAL", out.stderr)
                    self.assertEqual(self.records("HELP_TRACE"), [])
                    self.assert_no_client_and_released()

    def test_unknown_android_option_never_falls_back_to_all_devices(self):
        for tool in ("make", "mise"):
            with self.subTest(tool=tool):
                out = self.run_command(self.command(tool, "android"), ANDROID_FLAG="--deviceName")
                self.assertNotEqual(out.returncode, 0)
                self.assertIn("no exact Android device option", out.stderr)
                self.assert_no_client_and_released()

    def test_help_failure_is_propagated_without_running_the_app(self):
        for tool in ("make", "mise"):
            for kind in ("ios", "android"):
                with self.subTest(tool=tool, kind=kind):
                    out = self.run_command(self.command(tool, kind), HELP_EXIT="9")
                    self.assertEqual(out.returncode, 2 if tool == "make" else 9, out.stdout + out.stderr)
                    self.assert_no_client_and_released()

    def test_ios_requires_udid_in_the_installed_cli_help(self):
        for tool in ("make", "mise"):
            with self.subTest(tool=tool):
                out = self.run_command(self.command(tool, "ios"), IOS_FLAG="--simulator")
                self.assertNotEqual(out.returncode, 0)
                self.assertIn("no --udid option", out.stderr)
                self.assert_no_client_and_released()

    def test_missing_local_cli_stops_without_a_lease_or_download(self):
        (self.project / "node_modules" / ".bin" / "react-native").unlink()
        for tool in ("make", "mise"):
            for kind in ("ios", "android"):
                with self.subTest(tool=tool, kind=kind):
                    out = self.run_command(self.command(tool, kind))
                    self.assertNotEqual(out.returncode, 0)
                    self.assertIn("local React Native CLI", out.stderr)
                    self.assertEqual(self.records("EXAMPLE_TRACE"), [])
                    self.assertEqual(self.records("HELP_TRACE"), [])
                    self.assertEqual(self.records("CLIENT_TRACE"), [])

    def test_lease_selectors_and_local_cli_path_with_spaces(self):
        local = self.project / "local cli"
        local.symlink_to(self.bin / "react-native")
        for tool in ("make", "mise"):
            for kind, device in (("ios", "UDID-FLUTTER"), ("android", "Flutter_Pixel_API_35")):
                with self.subTest(tool=tool, kind=kind):
                    self.assert_rn(self.command(tool, kind), kind, RN_CLI=str(local),
                                   DEVLEASE_TTL="5m", DEVLEASE_WAIT="1s", DEVLEASE_ARGS=f"--device {device}")
                    args = self.records("EXAMPLE_TRACE")[-1]["args"]
                    for flag, value in (("--ttl", "5m"), ("--wait", "1s"), ("--device", device)):
                        self.assertEqual(args[args.index(flag) + 1], value)


if __name__ == "__main__":
    unittest.main()
