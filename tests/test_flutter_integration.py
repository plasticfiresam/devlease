"""Execute the standalone Flutter examples with the real CLI and fake devices."""
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
EXAMPLES = ROOT / "examples" / "flutter"
DEVICES = {"devices": [
    {"kind": "ios", "native_id": "UDID-FLUTTER", "name": "Flutter iPhone",
     "profile": "phone", "os": "27.0"},
    {"kind": "android", "native_id": "Flutter_Pixel_API_35", "name": "Flutter Pixel",
     "profile": "phone", "os": "35"},
]}


class FlutterIntegration(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.dir = Path(self.tmp.name)
        self.project = self.dir / "flutter project"
        self.project.mkdir()
        self.bin = self.dir / "bin"
        self.bin.mkdir()
        self.fake = self.dir / "devices.json"
        self.fake.write_text(json.dumps(DEVICES))
        home = self.dir / "home"
        home.mkdir()
        # No inherited tool configuration, leases, trust, or make flags.
        self.env = {
            "PATH": str(self.bin) + os.pathsep + os.defpath,
            "HOME": str(home),
            "PYTHONPATH": str(ROOT / "src"),
            "DEVLEASE_DIR": str(self.dir / "state"),
            "DEVLEASE_FAKE_FILE": str(self.fake),
            "DEVLEASE_HOLDER": "flutter example test",
            "EXAMPLE_TRACE": str(self.dir / "commands.jsonl"),
            "FLUTTER_TRACE": str(self.dir / "flutter.jsonl"),
            "MISE_CONFIG_DIR": str(self.dir / "mise-config"),
            "MISE_DATA_DIR": str(self.dir / "mise-data"),
            "MISE_CACHE_DIR": str(self.dir / "mise-cache"),
            "MISE_STATE_DIR": str(self.dir / "mise-state"),
            "XDG_CONFIG_HOME": str(self.dir / "config"),
            "XDG_DATA_HOME": str(self.dir / "data"),
            "XDG_CACHE_HOME": str(self.dir / "cache"),
            "XDG_STATE_HOME": str(self.dir / "state-xdg"),
        }
        self.executable("devlease", '''
import json, os, sys
from devlease.cli import main
with open(os.environ["EXAMPLE_TRACE"], "a") as trace:
    trace.write(json.dumps({"args": sys.argv[1:], "lease": os.getenv("DEVLEASE_LEASE")}) + "\\n")
raise SystemExit(main())
''')
        self.executable("flutter", '''
import json, os, subprocess, sys
state = subprocess.run([sys.executable, "-m", "devlease", "status", "--json"],
                       capture_output=True, text=True, check=True)
with open(os.environ["FLUTTER_TRACE"], "a") as trace:
    trace.write(json.dumps({"args": sys.argv[1:],
                           "device": os.getenv("DEVLEASE_DEVICE"),
                           "serial": os.getenv("DEVLEASE_SERIAL"),
                           "lease": os.getenv("DEVLEASE_LEASE"),
                           "state": json.loads(state.stdout)}) + "\\n")
raise SystemExit(int(os.getenv("FLUTTER_EXIT", "0")))
''')

    def executable(self, name, source):
        path = self.bin / name
        path.write_text(f"#!{sys.executable}\n" + source)
        path.chmod(0o755)

    def run_command(self, command, **env):
        return subprocess.run(command, cwd=self.project, env={**self.env, **env},
                              capture_output=True, text=True, timeout=20)

    def records(self, name):
        path = Path(self.env[name])
        return [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []

    def install_example(self, filename):
        source = EXAMPLES / filename
        self.assertTrue(source.is_file(), f"missing standalone Flutter example: {source}")
        shutil.copyfile(source, self.project / filename)

    def runner(self, name):
        path = shutil.which(name)
        if not path:
            self.skipTest(f"{name} is required to execute this example")
        return path

    def assert_run(self, command, kind, expected_code=0, **env):
        previous_calls = len(self.records("EXAMPLE_TRACE"))
        previous_flutter = len(self.records("FLUTTER_TRACE"))
        result = self.run_command(command, **env)
        self.assertEqual(result.returncode, expected_code, result.stdout + result.stderr)
        calls = self.records("EXAMPLE_TRACE")[previous_calls:]
        self.assertEqual(len(calls), 1, calls)
        self.assertIsNone(calls[0]["lease"], "the example must own the only devlease wrapper")
        self.assertEqual(calls[0]["args"][:3], ["run", "--kind", kind])
        self.assertIn("--boot", calls[0]["args"])
        flutter = self.records("FLUTTER_TRACE")[previous_flutter:]
        self.assertEqual(len(flutter), 1, flutter)
        record = flutter[0]
        device = "UDID-FLUTTER" if kind == "ios" else "Flutter_Pixel_API_35"
        serial = "UDID-FLUTTER" if kind == "ios" else "emulator-5554"
        self.assertEqual(record["device"], device)
        self.assertEqual(record["serial"], serial)
        self.assertEqual(record["args"], ["run", "-d", serial])
        active = [d for d in record["state"]["devices"] if d["lease"]]
        self.assertEqual(len(active), 1, active)
        self.assertEqual(active[0]["native_id"], device)
        self.assertEqual(str(active[0]["lease"]["id"]), record["lease"])
        status = self.run_command([sys.executable, "-m", "devlease", "status", "--json"])
        self.assertEqual(status.returncode, 0, status.stderr)
        state = json.loads(status.stdout)
        self.assertTrue(all(d["lease"] is None for d in state["devices"]))
        self.assertEqual(state["waiters"], [])
        log = self.fake.with_suffix(".log").read_text().splitlines()
        self.assertEqual(log[-2:], [f"boot {device}", f"shutdown {device}"])
        return result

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
            runner = self.runner(tool)
            self.install_example(filename)
            for kind in ("ios", "android"):
                with self.subTest(tool=tool, kind=kind):
                    command = [runner, f"flutter-{kind}"] if tool == "make" else [
                        runner, "run", "--skip-tools", f"flutter-{kind}"]
                    result = self.run_command(command, DEVLEASE_LEASE="999", DEVLEASE_SERIAL="outer")
                    self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                    self.assertIn("already inside devlease", result.stderr)
                    self.assertEqual(self.records("EXAMPLE_TRACE"), [])
                    self.assertEqual(self.records("FLUTTER_TRACE"), [])
                    self.assertFalse(self.fake.with_suffix(".log").exists())

    def test_make_reports_flutter_failure_and_releases_both_platforms(self):
        make = self.runner("make")
        self.install_example("Makefile")
        for kind in ("ios", "android"):
            with self.subTest(kind=kind):
                result = self.assert_run([make, f"flutter-{kind}"], kind,
                                         expected_code=2, FLUTTER_EXIT="7")
                self.assertIn("Error 7", result.stderr)

    def test_mise_returns_flutter_failure_and_releases_both_platforms(self):
        mise = self.runner("mise")
        self.install_example("mise.toml")
        for kind in ("ios", "android"):
            with self.subTest(kind=kind):
                self.assert_run([mise, "run", "--skip-tools", f"flutter-{kind}"], kind,
                                expected_code=7, FLUTTER_EXIT="7")

    def test_examples_accept_a_flutter_launcher_and_lease_selectors(self):
        self.executable("fvm", '''
import os, sys
assert sys.argv[1] == "flutter"
os.execv(os.path.join(os.path.dirname(__file__), "flutter"), sys.argv[1:])
''')
        for tool, filename in (("make", "Makefile"), ("mise", "mise.toml")):
            runner = self.runner(tool)
            self.install_example(filename)
            for kind, device in (("ios", "UDID-FLUTTER"), ("android", "Flutter_Pixel_API_35")):
                with self.subTest(tool=tool, kind=kind):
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
