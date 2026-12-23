"""Execute the standalone Flutter examples with the real CLI and fake devices."""
import unittest
from integration_helpers import MobileFixture, ROOT


class FlutterIntegration(MobileFixture):
    examples = ROOT / "examples" / "flutter"
    client_name = "flutter"
    target = "flutter"

    def test_make_runs_both_platforms_with_one_lease_and_serial(self):
        make = self.runner("make")
        self.install_example("Makefile")
        for kind in ("ios", "android"):
            with self.subTest(kind=kind):
                self.assert_run([make, f"flutter-{kind}"], kind)

    def test_mise_runs_both_platforms_with_one_lease_and_serial(self):
        mise = self.runner("mise")
        self.install_example("mise.toml")
        for kind in ("ios", "android"):
            with self.subTest(kind=kind):
                self.assert_run([mise, "run", "--skip-tools", f"flutter-{kind}"], kind)

    def test_examples_refuse_an_outer_lease_without_starting_another_run(self):
        for tool, filename in (("make", "Makefile"), ("mise", "mise.toml")):
            for kind in ("ios", "android"):
                with self.subTest(tool=tool, kind=kind):
                    runner = self.runner(tool)
                    self.install_example(filename)
                    command = [runner, f"flutter-{kind}"] if tool == "make" else [
                        runner, "run", "--skip-tools", f"flutter-{kind}"]
                    result = self.run_command(command, DEVLEASE_LEASE="999", DEVLEASE_SERIAL="outer")
                    self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                    self.assertIn("already inside devlease", result.stderr)
                    self.assertEqual(self.records("EXAMPLE_TRACE"), [])
                    self.assertEqual(self.records("CLIENT_TRACE"), [])
                    self.assertFalse(self.fake.with_suffix(".log").exists())

    def test_make_reports_flutter_failure_and_releases_both_platforms(self):
        make = self.runner("make")
        self.install_example("Makefile")
        for kind in ("ios", "android"):
            with self.subTest(kind=kind):
                result = self.assert_run([make, f"flutter-{kind}"], kind,
                                         expected_code=2, CLIENT_EXIT="7")
                self.assertIn("Error 7", result.stderr)

    def test_mise_returns_flutter_failure_and_releases_both_platforms(self):
        mise = self.runner("mise")
        self.install_example("mise.toml")
        for kind in ("ios", "android"):
            with self.subTest(kind=kind):
                self.assert_run([mise, "run", "--skip-tools", f"flutter-{kind}"], kind,
                                expected_code=7, CLIENT_EXIT="7")

    def test_shutdown_failure_reports_pending_cleanup_and_preserves_flutter_errors(self):
        for tool in ("make", "mise"):
            for kind in ("ios", "android"):
                for code in (0, 7):
                    with self.subTest(tool=tool, kind=kind, code=code):
                        self.assert_run(self.command(tool, kind), kind,
                                        expected_code=2 if tool == "make" else (code or 1),
                                        CLIENT_EXIT=str(code), shutdown_failure=True)

    def test_examples_accept_a_flutter_launcher_and_lease_selectors(self):
        self.executable("fvm", '''
import os, sys
assert sys.argv[1] == "flutter"
os.execv(os.path.join(os.path.dirname(__file__), "flutter"), sys.argv[1:])
''')
        for tool, filename in (("make", "Makefile"), ("mise", "mise.toml")):
            for kind, device in (("ios", "UDID-FLUTTER"), ("android", "Flutter_Pixel_API_35")):
                with self.subTest(tool=tool, kind=kind):
                    runner = self.runner(tool)
                    self.install_example(filename)
                    command = [runner, f"flutter-{kind}"] if tool == "make" else [
                        runner, "run", "--skip-tools", f"flutter-{kind}"]
                    self.assert_run(command, kind, FLUTTER="fvm flutter", DEVLEASE_TTL="5m",
                                    DEVLEASE_WAIT="1s", DEVLEASE_ARGS=f"--device {device}")
                    args = self.records("EXAMPLE_TRACE")[-1]["args"]
                    self.assertEqual(args[args.index("--ttl") + 1], "5m")
                    self.assertEqual(args[args.index("--wait") + 1], "1s")
                    self.assertEqual(args[args.index("--device") + 1], device)


if __name__ == "__main__":
    unittest.main()
