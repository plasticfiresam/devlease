"""Talks to the real simulators and emulators (or to a file in tests)."""
import json
import fcntl
import os
import platform
import re
import shlex
import shutil
import signal
import socket
import subprocess
import sys
import time
import uuid
from pathlib import Path

from .db import state_dir


class BackendError(RuntimeError):
    pass


class _CommandTimeout(BackendError):
    pass


def _group_exists(pgid):
    try:
        os.killpg(pgid, 0)
        return True
    except ProcessLookupError:
        return False
    except PermissionError:
        return True


def _forget_group(record):
    record.unlink(missing_ok=True)
    record.with_suffix(".lock").unlink(missing_ok=True)


def owned_groups(device_id):
    return list(state_dir().glob(f"process-{device_id}-*.json"))


def _read_group(record):
    pgid = json.loads(record.read_text())["pgid"]
    if type(pgid) is not int or pgid <= 1 or pgid == os.getpgrp():
        raise ValueError("invalid owned process group")
    return pgid


def _wait_token(token, deadline):
    while True:
        try:
            fcntl.flock(token, fcntl.LOCK_EX | fcntl.LOCK_NB)
            return
        except BlockingIOError:
            if time.monotonic() >= deadline:
                raise BackendError("owned process group has not stopped; retry release")
            time.sleep(.01)


def owned_busy(device_id):
    """Called under the device lock; never infer death from an unlocked token alone."""
    for record in owned_groups(device_id):
        with record.with_suffix(".lock").open("a") as token:
            try:
                fcntl.flock(token, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                return True
            try:
                pgid = _read_group(record)
            except (OSError, ValueError, KeyError, TypeError):
                # The launch gate is opened only after this record has been written.
                _forget_group(record)
                continue
            if _group_exists(pgid):
                return True  # surviving descendants without the token: ownership is unknown
            _forget_group(record)
    return False


def stop_owned(device_id, deadline):
    """Stop registered groups before backend cleanup, under the same device lock.

    Only group members inherit the private flock token. While it is locked, their PGID
    cannot be reused by an unrelated group. An unlocked token with a surviving group is
    ambiguous and stays reserved rather than authorizing a signal to an unknown process.
    """
    for record in owned_groups(device_id):
        with record.with_suffix(".lock").open("a") as token:
            try:
                fcntl.flock(token, fcntl.LOCK_EX | fcntl.LOCK_NB)
                locked = False
            except BlockingIOError:
                locked = True
            try:
                pgid = _read_group(record)
            except (OSError, ValueError, KeyError, TypeError):
                if locked:
                    # The owner may have died before publishing a PGID. Its gated helper
                    # cannot launch work and will close this token after observing EOF.
                    _wait_token(token, deadline)
                _forget_group(record)
                continue
            if locked:
                try:
                    os.killpg(pgid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                _wait_token(token, deadline)
            elif _group_exists(pgid):
                raise BackendError("owned process token is unavailable but its group still exists; "
                                   "confirm the original command has stopped before retrying release")
            _forget_group(record)


if sys.platform == "darwin" and not hasattr(os, "waitid"):
    # Some macOS Python 3.11 builds omit the wrapper. waitpid/poll would reap
    # the leader and let its PID be reused before the final group signal.
    import ctypes
    import errno

    class _DarwinSiginfo(ctypes.Structure):
        # Darwin <sys/signal.h>, including the unused fields and reserved space.
        _fields_ = [
            ("si_signo", ctypes.c_int), ("si_errno", ctypes.c_int), ("si_code", ctypes.c_int),
            ("si_pid", ctypes.c_int), ("si_uid", ctypes.c_uint), ("si_status", ctypes.c_int),
            ("si_addr", ctypes.c_void_p), ("si_value", ctypes.c_void_p),
            ("si_band", ctypes.c_long), ("padding", ctypes.c_ulong * 7),
        ]

    _waitid = ctypes.CDLL(None, use_errno=True).waitid
    _waitid.argtypes = (ctypes.c_int, ctypes.c_uint, ctypes.POINTER(_DarwinSiginfo), ctypes.c_int)
    _waitid.restype = ctypes.c_int

    def _peek_exit(pid):
        info = _DarwinSiginfo()
        while _waitid(os.P_PID, pid, ctypes.byref(info), os.WEXITED | os.WNOWAIT | os.WNOHANG) < 0:
            error = ctypes.get_errno()
            if error != errno.EINTR:
                raise OSError(error, os.strerror(error))
        return info if info.si_pid == pid else None
else:
    def _peek_exit(pid):
        return os.waitid(os.P_PID, pid, os.WEXITED | os.WNOWAIT | os.WNOHANG)


class OwnedProcess:
    """Publish ownership before opening the launch gate; retain an unreaped PGID anchor."""
    def __init__(self, command, device_id, deadline, *, env=None, lock_fd=None, quiet=False):
        self.record = state_dir() / f"process-{device_id}-{uuid.uuid4().hex}.json"
        self.pipe = None
        self.process = None
        self.outcome = None
        self.result_fd, result_write = os.pipe()
        with self.record.with_suffix(".lock").open("a") as token:
            fcntl.flock(token, fcntl.LOCK_EX)
            self.record.write_text("{}")
            read, self.pipe = os.pipe()
            try:
                with open(os.devnull, "wb") as log:
                    self.process = subprocess.Popen(
                        [sys.executable, "-c", "import json,sys;from devlease.cli import supervise;"
                         "raise SystemExit(supervise(json.loads(sys.argv[1]),int(sys.argv[2]),"
                         "float(sys.argv[3]),sys.argv[4],int(sys.argv[5]),int(sys.argv[6])))",
                         json.dumps(command), str(read), str(deadline), "startup" if quiet else "command",
                         str(token.fileno()), str(result_write)], env=env,
                        stdout=log if quiet else None, stderr=log if quiet else None,
                        pass_fds=(read, token.fileno(), result_write) + (() if lock_fd is None else (lock_fd,)),
                        start_new_session=True)
            except BaseException:
                os.close(self.pipe)
                self.pipe = None
                os.close(self.result_fd)
                self.result_fd = None
                _forget_group(self.record)
                raise
            finally:
                os.close(read)
                os.close(result_write)
        # No parent retains the private token when the process record becomes visible.
        try:
            self.record.write_text(json.dumps({"pgid": self.process.pid}))
        except BaseException:
            self.finish()
            raise

    def start(self):
        os.write(self.pipe, b"S")

    def exited(self):
        info = _peek_exit(self.process.pid)
        # Darwin can also report a stopped child despite WEXITED. A stop is not death.
        return info if info and info.si_code in (os.CLD_EXITED, os.CLD_KILLED, os.CLD_DUMPED) else None

    def finish(self, *, preserve=False):
        if self.process.returncode is not None:
            return self.process.returncode
        if self.pipe is not None:
            if preserve:
                try:
                    os.write(self.pipe, b"D")
                except BrokenPipeError:
                    preserve = False
            os.close(self.pipe)
            self.pipe = None
        # Do not reap the leader before the final group signal: its PID is our anchor,
        # including when the supervisor itself received SIGKILL.
        if preserve:
            deadline = time.monotonic() + 2
            while not self.exited() and time.monotonic() < deadline:
                time.sleep(.01)
            preserve = bool(self.exited() and self.exited().si_status == 0)
        if not preserve:
            try:
                os.killpg(self.process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            except PermissionError:
                # Darwin reports EPERM for a group containing only zombies. It is safe
                # only with our unreaped, exited leader and no inherited lifetime token.
                with self.record.with_suffix(".lock").open("a") as token:
                    try:
                        fcntl.flock(token, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    except BlockingIOError:
                        raise
                    if not self.exited():
                        raise
            with self.record.with_suffix(".lock").open("a") as token:
                _wait_token(token, time.monotonic() + 2)
        try:
            result = self.process.wait(timeout=2)
        except subprocess.TimeoutExpired as e:
            raise BackendError("owned supervisor has not exited; retry release") from e
        if self.result_fd is not None:
            try:
                os.set_blocking(self.result_fd, False)
                payload = os.read(self.result_fd, 2048)
                if payload:
                    self.outcome = json.loads(payload)
            except (OSError, ValueError):
                pass  # A killed/stopped supervisor supplies no reliable outcome.
            finally:
                os.close(self.result_fd)
                self.result_fd = None
        _forget_group(self.record)
        return result


def _run(cmd, timeout=120, input=None, *, lock_fds=(), already_stopped=None, text=True):
    """Run a bounded backend command inheriting every protected device lock.

    An Android console port may belong to a different registry entry than
    the running AVD. Both must stay reserved even if the caller dies before
    the child acts on that port. Return None only for an expected diagnostic
    matching ``already_stopped``; other failures raise BackendError.
    """
    try:
        out = subprocess.run(cmd, capture_output=True, text=text, timeout=timeout, input=input,
                             pass_fds=lock_fds)
    except OSError as e:
        raise BackendError(f"could not execute {cmd[0]}: {e}") from e
    except subprocess.TimeoutExpired as e:
        raise _CommandTimeout(f"{' '.join(cmd)} timed out after {timeout}s") from e
    if out.returncode != 0:
        if already_stopped and re.search(already_stopped, out.stderr + out.stdout):
            return None
        raise BackendError(f"{' '.join(cmd)} failed: {(out.stderr or out.stdout).strip()}")
    return out.stdout


def sdk_root() -> Path:
    for var in ("ANDROID_HOME", "ANDROID_SDK_ROOT"):
        if os.environ.get(var):
            return Path(os.environ[var])
    return Path.home() / "Library" / "Android" / "sdk"


def sdk_tool(*parts: str) -> str:
    path = sdk_root().joinpath(*parts)
    if path.exists():
        return str(path)
    found = shutil.which(parts[-1])
    if not found:
        raise BackendError(f"{parts[-1]} not found under {sdk_root()} or in PATH")
    return found


def ios_profile(name: str) -> str:
    return "tablet" if name.startswith("iPad") else "phone"


def valid_app_id(app_id):
    return (isinstance(app_id, str) and len(app_id) <= 255 and
            re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_-]*(?:\.[A-Za-z0-9_][A-Za-z0-9_-]*)+", app_id) is not None)


def validate_app_id(app_id):
    if not valid_app_id(app_id):
        raise BackendError("malformed application ID")
    return app_id


def removable(apps, app_id):
    validate_app_id(app_id)
    matches = [app for app in apps if app["id"] == app_id]
    if len(matches) != 1 or matches[0]["type"] != "user":
        raise BackendError("only a currently installed user app may be uninstalled; system/unknown apps are protected")


class IOS:
    kind = "ios"

    def list_devices(self):
        """Read available iOS simulators and their power state in a single simctl call.

        Keep shutdown and transitional devices in the pool, but only treat an
        explicit Booted state as evidence for the service's idle timer.
        """
        data = json.loads(_run(["xcrun", "simctl", "list", "devices", "available", "-j"], timeout=10))
        found = []
        for runtime, devices in data["devices"].items():
            m = re.search(r"\.iOS-(\d+)-(\d+)", runtime)
            if not m:
                continue
            for d in devices:
                found.append({"native_id": d["udid"], "name": d["name"], "booted": d.get("state") == "Booted",
                              "runtime_state": "off" if d.get("state") == "Shutdown" else "unknown",
                              "profile": ios_profile(d["name"]), "os": f"{m[1]}.{m[2]}"})
        return found

    def running_devices(self, inventory):
        """Return (UDID, None) pairs for booted simulators from this scan.

        iOS devices have stable UDIDs and no console port. Reuse the inventory
        so registration and idle detection observe the same simulator state.
        """
        return [(d["native_id"], None) for d in inventory if d["booted"]]

    def boot(self, device, *, lock_fd=None, timeout=300):
        deadline = time.monotonic() + timeout
        lock_fds = () if lock_fd is None else (lock_fd,)
        _run(["xcrun", "simctl", "boot", device["native_id"]], timeout=timeout, lock_fds=lock_fds,
             already_stopped=r"current state: Booted\b")
        _run(["xcrun", "simctl", "bootstatus", device["native_id"], "-b"],
             timeout=max(.001, deadline - time.monotonic()), lock_fds=lock_fds)

    def shutdown(self, device, *, lock_fds=(), timeout=30):
        _run(["xcrun", "simctl", "shutdown", device["native_id"]], timeout=timeout, lock_fds=lock_fds,
             already_stopped=r"current state: Shutdown\b")

    def serial(self, device):
        return device["native_id"]

    def list_apps(self, device, *, lock_fds=(), timeout=20):
        import plistlib
        deadline = time.monotonic() + timeout
        output = _run(["xcrun", "simctl", "listapps", device["native_id"]],
                      timeout=timeout, lock_fds=lock_fds, text=False)
        try:
            data = plistlib.loads(output if isinstance(output, bytes) else output.encode())
        except plistlib.InvalidFileException:
            # simctl versions that emit OpenStep plists need the platform parser.
            source = output.decode() if isinstance(output, bytes) else output
            xml = _run(["plutil", "-convert", "xml1", "-o", "-", "--", "-"], input=source,
                       timeout=max(.001, deadline - time.monotonic()), lock_fds=lock_fds)
            data = plistlib.loads(xml.encode())
        if not isinstance(data, dict):
            raise BackendError("invalid simctl application inventory")
        apps = []
        for app_id, info in data.items():
            if not isinstance(info, dict):
                raise BackendError("invalid simctl application metadata")
            app_type = {"User": "user", "System": "system"}.get(info.get("ApplicationType"), "unknown")
            name = info.get("CFBundleDisplayName") or info.get("CFBundleName")
            apps.append({"id": app_id, "name": name if isinstance(name, str) else None, "type": app_type})
        return sorted(apps, key=lambda a: a["id"])

    def uninstall_app(self, device, app_id, *, lock_fds=(), timeout=30):
        deadline = time.monotonic() + timeout
        validate_app_id(app_id)
        removable(self.list_apps(device, lock_fds=lock_fds, timeout=min(20, timeout)), app_id)
        _run(["xcrun", "simctl", "uninstall", device["native_id"], app_id],
             timeout=max(.001, deadline - time.monotonic()), lock_fds=lock_fds)

    def create(self, name, profile, os_version, image=""):
        types = json.loads(_run(["xcrun", "simctl", "list", "devicetypes", "-j"]))["devicetypes"]
        matches = [t for t in types if t["name"] == profile]
        if not matches:
            raise BackendError(f"no simulator device type named '{profile}'")
        runtime = "com.apple.CoreSimulator.SimRuntime.iOS-" + os_version.replace(".", "-")
        udid = _run(["xcrun", "simctl", "create", name, matches[0]["identifier"], runtime]).strip()
        return udid

    def delete(self, device):
        _run(["xcrun", "simctl", "delete", device["native_id"]])


class Android:
    kind = "android"

    def _avd_dir(self) -> Path:
        return Path(os.environ.get("ANDROID_AVD_HOME") or Path.home() / ".android" / "avd")

    def list_devices(self):
        found = []
        for ini in sorted(self._avd_dir().glob("*.ini")):
            name = ini.stem
            config = self._avd_dir() / f"{name}.avd" / "config.ini"
            text = config.read_text() if config.is_file() else ""
            m = re.search(r"image\.sysdir\.1\s*=\s*system-images/android-([\w.]+)/", text)
            api = m[1] if m else ""
            tablet = re.search(r"tablet|pad|pixel_c", name + text.partition("hw.device.name")[2][:40], re.I)
            found.append({"native_id": name, "name": name,
                          "profile": "tablet" if tablet else "phone", "os": api})
        return found

    def idle_ports(self, ports):
        """A missing AVD can still be running, including after --keep-booted."""
        try:
            listing = _run([sdk_tool("platform-tools", "adb"), "devices"], timeout=3)
        except BackendError:
            return set()
        if not listing.startswith("List of devices attached"):
            return set()
        occupied = {int(p) for p in re.findall(r"^emulator-(\d+)\s", listing, re.M)}
        idle = set()
        for port in ports - occupied:
            try:
                with socket.socket() as console, socket.socket() as transport:
                    console.bind(("127.0.0.1", port))
                    transport.bind(("127.0.0.1", port + 1))
            except OSError:
                continue
            idle.add(port)
        return idle

    def serial(self, device):
        return f"emulator-{device['port']}"

    def verify_assignment(self, device):
        """An unbooted lease may target an idle pair or its own running AVD only."""
        if device["port"] not in self.idle_ports({device["port"]}):
            self._verify_avd(sdk_tool("platform-tools", "adb"), device, time.monotonic() + 3)

    def running_devices(self, inventory):
        """Return (AVD name, actual console port) pairs for online Android emulators.

        An AVD launched manually need not use the registry's assigned port. Match
        only emulator serials in adb's device state, never physical or offline
        transports. Resolve each name independently: an unavailable console
        invalidates that observation, not the other emulators. The monitor
        intersects the results with the pool and shutdown verifies the name
        again before issuing a kill.
        """
        self.observation = {}
        if not inventory:
            return []
        adb = sdk_tool("platform-tools", "adb")
        listing = _run([adb, "devices"], timeout=3)
        if not listing.startswith("List of devices attached"):
            raise BackendError("invalid adb device inventory")
        deadline = time.monotonic() + 10
        transports = re.findall(r"^emulator-([0-9]+)[ \t]+(\S+)", listing, re.M)
        uncertain = any(state != "device" for _, state in transports)
        running = []
        duplicates = set()
        for port, state in transports:
            if state != "device":
                continue
            try:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise BackendError("emulator identity discovery budget exceeded")
                name = self._avd_name(adb, f"emulator-{port}", min(3, remaining))
                if not name:
                    raise BackendError("empty emulator identity")
            except BackendError as e:
                print(f"devlease: cannot identify emulator-{port}: {e}", file=sys.stderr)
                uncertain = True
                continue
            if any(n == name for n, _ in running):
                duplicates.add(name)
            running.append((name, int(port)))
        ports = dict(running)
        self.observation = {
            d["native_id"]: {"state": "unknown" if d["native_id"] in duplicates else
                            "running" if d["native_id"] in ports else "unknown" if uncertain else "off",
                            "port": ports.get(d["native_id"]),
                            "error": "Offline or unidentified emulator" if uncertain and d["native_id"] not in ports
                                     else "Multiple emulators have this AVD identity" if d["native_id"] in duplicates else None}
            for d in inventory}
        return [(n, p) for n, p in running if n not in duplicates]

    def _avd_name(self, adb, serial, timeout, lock_fds=(), absent=None):
        """Read the console's first response line, excluding the trailing OK.

        The caller supplies the remaining command budget and, for protected
        operations, the device locks inherited by adb. Only an explicitly
        allowed absence diagnostic returns None; other command errors propagate.
        """
        output = _run([adb, "-s", serial, "emu", "avd", "name"], timeout=timeout,
                      lock_fds=lock_fds, already_stopped=absent)
        return None if output is None else output.partition("\n")[0].strip()

    def _verify_avd(self, adb, device, deadline, lock_fds=(), *, absent=None):
        """Confirm the expected AVD still owns the serial within the caller's deadline.

        Return False for a confirmed, allowed absence. A different or empty
        name is an error, never permission to act on a recycled console port.
        """
        serial = self.serial(device)
        name = self._avd_name(adb, serial, max(.001, deadline - time.monotonic()), lock_fds, absent)
        if name is None:
            return False
        if name != device["native_id"]:
            raise BackendError(f"{serial}: expected AVD {device['native_id']}, got {name or 'unknown'}")
        return True

    def boot(self, device, *, lock_fd=None, timeout=300):
        adb = sdk_tool("platform-tools", "adb")
        serial = self.serial(device)
        deadline = time.monotonic() + timeout
        lock_fds = () if lock_fd is None else (lock_fd,)
        try:
            ready = _run([adb, "-s", serial, "shell", "getprop", "sys.boot_completed"],
                         timeout=min(2, timeout / 10), lock_fds=lock_fds)
        except BackendError:
            ready = ""
        if ready.strip() == "1":
            self._verify_avd(adb, device, deadline, lock_fds)
            return  # release --keep-booted can leave an already running leased AVD
        emulator = sdk_tool("emulator", "emulator")
        process = OwnedProcess([emulator, "-avd", device["native_id"], "-port", str(device["port"]),
                                "-no-snapshot-save", "-no-boot-anim"], device["id"], deadline,
                               lock_fd=lock_fd, quiet=True)
        try:
            process.start()
            while time.monotonic() < deadline:
                if process.exited():
                    raise BackendError(f"{serial} emulator exited during boot")
                try:
                    out = _run([adb, "-s", serial, "shell", "getprop", "sys.boot_completed"],
                               timeout=max(.001, min(5, deadline - time.monotonic())), lock_fds=lock_fds)
                except BackendError:
                    out = ""  # adb can be unavailable until this emulator has started
                if out.strip() == "1":
                    self._verify_avd(adb, device, deadline, lock_fds)
                    if process.finish(preserve=True) != 0:
                        raise BackendError(f"{serial} startup observer exited before boot handoff")
                    return
                time.sleep(min(.5, max(0, deadline - time.monotonic())))
            raise BackendError(f"{serial} did not finish booting within the lease boot budget")
        except BaseException:
            if process.process.returncode is None:
                process.finish()
            raise

    def shutdown(self, device, *, lock_fds=(), timeout=30):
        serial = self.serial(device)
        adb = sdk_tool("platform-tools", "adb")
        absent = rf"error: device ['\"]?{re.escape(serial)}['\"]? not found\b"
        deadline = time.monotonic() + timeout

        def serial_absent():
            remaining = deadline - time.monotonic()
            if remaining > 0:
                try:
                    return _run([adb, "-s", serial, "get-state"], timeout=remaining, lock_fds=lock_fds,
                                already_stopped=absent) is None
                except _CommandTimeout as e:
                    raise BackendError(f"{serial} did not shut down within {timeout}s: {e}") from e
            raise BackendError(f"{serial} did not shut down within {timeout}s")

        try:
            if not self._verify_avd(adb, device, deadline, lock_fds, absent=absent):
                return
            if _run([adb, "-s", serial, "emu", "kill"], timeout=max(.001, deadline - time.monotonic()),
                    lock_fds=lock_fds, already_stopped=absent) is None:
                return
        except BackendError as e:
            # A closed console alone does not prove the emulator is gone. Without a kill
            # acknowledgement, check once rather than waiting for a shutdown we didn't start.
            refused = f"error: could not connect to TCP port {device['port']}: Connection refused"
            if not str(e).endswith(refused) or not serial_absent():
                raise
            return

        # The console acknowledges kill before the emulator exits.
        while not serial_absent():
            time.sleep(min(.1, max(0, deadline - time.monotonic())))

    def _app_target(self, device, deadline, lock_fds):
        """Pin app reads and deletion to one connection, not a reusable console port."""
        adb = sdk_tool("platform-tools", "adb")
        serial = self.serial(device)

        def transport():
            listing = _run([adb, "devices", "-l"], lock_fds=lock_fds,
                           timeout=max(.001, min(3, deadline - time.monotonic())))
            ids = re.findall(rf"^{re.escape(serial)}[ \t]+device[ \t]+.*?\btransport_id:([1-9]\d*)\b",
                             listing, re.M)
            if len(ids) != 1:
                raise BackendError(f"{serial}: cannot identify a unique online adb transport")
            return ids[0]

        connection = transport()
        self._verify_avd(adb, device, deadline, lock_fds)
        if transport() != connection:
            raise BackendError(f"{serial}: adb transport changed during AVD verification")
        return [adb, "-t", connection]

    def list_apps(self, device, *, lock_fds=(), timeout=20):
        deadline = time.monotonic() + timeout
        target = self._app_target(device, deadline, lock_fds)
        return self._packages(target, deadline, lock_fds)

    def _packages(self, target, deadline, lock_fds):
        def packages(flag=None):
            command = [*target, "shell", "pm", "list", "packages"]
            if flag:
                command.append(flag)
            output = _run(command, timeout=max(.001, deadline - time.monotonic()), lock_fds=lock_fds)
            lines = [line.strip() for line in output.splitlines() if line.strip()]
            if any(not re.fullmatch(r"package:[A-Za-z0-9_.]+", line) for line in lines):
                raise BackendError("invalid Android application inventory")
            return {line.removeprefix("package:") for line in lines}

        all_apps, system, user = packages(), packages("-s"), packages("-3")
        return [{"id": app_id, "name": None,
                 "type": "system" if app_id in system else "user" if app_id in user else "unknown"}
                for app_id in sorted(all_apps)]

    def uninstall_app(self, device, app_id, *, lock_fds=(), timeout=30):
        validate_app_id(app_id)
        deadline = time.monotonic() + timeout
        target = self._app_target(device, deadline, lock_fds)
        removable(self._packages(target, deadline, lock_fds), app_id)
        output = _run([*target, "uninstall", app_id],
                      timeout=max(.001, deadline - time.monotonic()), lock_fds=lock_fds)
        if output.strip() != "Success":
            raise BackendError(f"Android uninstall failed: {output.strip() or 'empty response'}")

    def create(self, name, profile, api, image=""):
        arch = "arm64-v8a" if platform.machine() == "arm64" else "x86_64"
        package = image or f"system-images;android-{api};google_apis;{arch}"
        root = sdk_root()
        if not (root / package.replace(";", "/")).is_dir():
            installed = sorted(";".join(path.relative_to(root).parts)
                               for path in (root / "system-images" / f"android-{api}").glob("*/*")
                               if path.is_dir())
            if installed:
                options = " or ".join(f"--image {shlex.quote(item)}" for item in installed)
                raise BackendError(f"system image '{package}' is not installed; "
                                   f"retry with an installed image for API {api}: {options}")
            raise BackendError(f"system image '{package}' is not installed; "
                               f"install it with: sdkmanager \"{package}\"")
        _run([sdk_tool("cmdline-tools", "latest", "bin", "avdmanager"), "create", "avd",
              "-n", name, "-k", package, "-d", profile], input="no\n")
        return name

    def delete(self, device):
        _run([sdk_tool("cmdline-tools", "latest", "bin", "avdmanager"), "delete", "avd",
              "-n", device["native_id"]])


class Fake:
    """Devices listed in $DEVLEASE_FAKE_FILE; boots and creations are appended to its log."""

    def __init__(self, kind):
        self.kind = kind
        self.path = Path(os.environ["DEVLEASE_FAKE_FILE"])

    def _data(self):
        return json.loads(self.path.read_text())

    def _log(self, line):
        with open(self.path.with_suffix(".log"), "a") as f:
            f.write(line + "\n")

    def list_devices(self):
        return [d for d in self._data()["devices"] if d["kind"] == self.kind]

    def running_devices(self, inventory):
        """Reconstruct running devices without calling host tools in tests.

        Start with the fixture's manual boots, then replay CLI boot and shutdown
        records in order. Intersect with this platform's current inventory so
        removed devices cannot keep an idle timer alive.
        """
        running = {d["native_id"] for d in inventory if d.get("booted")}
        log = self.path.with_suffix(".log")
        if log.exists():
            for line in log.read_text().splitlines():
                action, _, name = line.partition(" ")
                if action == "boot":
                    running.add(name)
                elif action == "shutdown":
                    running.discard(name)
        if self._data().get("runtime_error"):
            raise BackendError(self._data()["runtime_error"])
        ports = {d["native_id"]: d.get("running_port", d.get("port")) for d in inventory}
        runtime = self.path.with_suffix(".runtime")
        if runtime.exists():
            for line in runtime.read_text().splitlines():
                kind, name, port = json.loads(line)
                if kind == self.kind:
                    ports[name] = port
        self.observation = {
            d["native_id"]: {"state": "unknown" if self.kind == "android" and d["native_id"] in running
                            and ports[d["native_id"]] is None else
                            "running" if d["native_id"] in running else d.get("runtime_state", "off"),
                            "port": ports[d["native_id"]] if d["native_id"] in running else None,
                            "error": None}
            for d in inventory}
        return [(name, item["port"]) for name, item in self.observation.items() if item["state"] == "running"]

    def boot(self, device, *, lock_fd=None, timeout=300):
        if self._data().get("boot_error"):
            raise BackendError(self._data()["boot_error"])
        with self.path.with_suffix(".runtime").open("a") as runtime:
            runtime.write(json.dumps([self.kind, device["native_id"],
                                      device["port"] if self.kind == "android" else None]) + "\n")
        self._log(f"boot {device['native_id']}")

    def shutdown(self, device, *, lock_fds=(), timeout=30):
        if self._data().get("shutdown_error"):
            raise BackendError(self._data()["shutdown_error"])
        self._log(f"shutdown {device['native_id']}")

    def idle_ports(self, ports):
        return ports.difference(self._data().get("busy_ports", []))

    def verify_assignment(self, device):
        running = self.running_devices(self.list_devices())
        if (device["native_id"], device["port"]) in running:
            return
        if device["port"] not in self.idle_ports({device["port"]}):
            raise BackendError("emulator port in use by another AVD")

    def serial(self, device):
        return f"emulator-{device['port']}" if self.kind == "android" else device["native_id"]

    def list_apps(self, device, *, lock_fds=(), timeout=20):
        data = self._data()
        if data.get("apps_error"):
            raise BackendError(data["apps_error"])
        apps = data.get("apps", {}).get(device["native_id"], [])
        removed = set()
        log = self.path.with_suffix(".log")
        if log.exists():
            prefix = f"uninstall {device['native_id']} "
            removed = {line.removeprefix(prefix) for line in log.read_text().splitlines() if line.startswith(prefix)}
        return [dict(id=a["id"], name=a.get("name"), type=a.get("type", "unknown"))
                for a in apps if a["id"] not in removed]

    def uninstall_app(self, device, app_id, *, lock_fds=(), timeout=30):
        removable(self.list_apps(device, lock_fds=lock_fds, timeout=timeout), app_id)
        if self._data().get("uninstall_error"):
            raise BackendError(self._data()["uninstall_error"])
        self._log(f"uninstall {device['native_id']} {app_id}")

    def create(self, name, profile, os_version, image=""):
        data = self._data()
        if profile == "unavailable":
            raise BackendError("system image is not installed")
        data["devices"].append({"kind": self.kind, "native_id": name, "name": name,
                                "profile": "tablet" if "pad" in name.lower() else "phone",
                                "os": os_version})
        self.path.write_text(json.dumps(data))
        self._log(f"create {name}")
        return name

    def delete(self, device):
        data = self._data()
        data["devices"] = [d for d in data["devices"] if d["native_id"] != device["native_id"]]
        self.path.write_text(json.dumps(data))


def get(kind: str):
    if os.environ.get("DEVLEASE_FAKE_FILE"):
        return Fake(kind)
    return {"ios": IOS, "android": Android}[kind]()
