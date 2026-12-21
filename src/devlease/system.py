"""Host memory, per-device memory, disk and the cache whitelist the web page can clean."""
import os
import re
import shutil
import subprocess
import sys
import threading
import time
from pathlib import Path

HOME = Path.home()


def _out(cmd, timeout=20, *, text=True):
    try:
        return subprocess.run(cmd, capture_output=True, text=text, timeout=timeout).stdout
    except (OSError, subprocess.TimeoutExpired):
        return "" if text else b""


def memory() -> dict | None:
    total = int(_out(["sysctl", "-n", "hw.memsize"]).strip() or 0)
    vm = _out(["vm_stat"])
    if not total or not vm:
        return None
    page = int(re.search(r"page size of (\d+)", vm)[1]) if "page size of" in vm else 16384
    pages = {m[1].strip(): int(m[2]) for m in re.finditer(r"^(.+?):\s+(\d+)\.", vm, re.M)}
    available = sum(pages.get(k, 0) for k in ("Pages free", "Pages inactive", "Pages speculative")) * page
    return {"total": total, "used": max(0, total - available)}


def processes(limit=8):
    """Use one process list for both RSS views. Executable names may contain spaces."""
    # Darwin truncates ucomm to 16 bytes. Give comm room for a full path (MAXPATHLEN);
    # ps pads in bytes, so slice the columns before decoding non-ASCII process names.
    title = "EXEC".ljust(1024, "_") if sys.platform == "darwin" else "EXEC"
    output = _out(["ps", "-axww", "-o", "rss=RSS", "-o", f"comm={title}", "-o", "command=ARGS"], text=False)
    header, _, rows = output.partition(b"\n")
    if not re.fullmatch(rb"\s*RSS\s+EXEC_*\s+ARGS\s*", header):
        return None
    executable, args = header.index(b"EXEC"), header.index(b"ARGS")
    usage: dict[str, int] = {}
    merged: dict[str, int] = {}
    for line in rows.splitlines():
        rss = line[:executable].strip()
        if not rss.isdigit():
            continue
        size = int(rss) * 1024
        name = os.path.basename(line[executable:args].strip()).decode(errors="replace")
        merged[name] = merged.get(name, 0) + size
        command = line[args:].decode(errors="replace")
        match = re.search(r"CoreSimulator/Devices/([0-9A-F-]{36})/", command)
        if not match:
            match = re.search(r"(?:^|/)(?:qemu-system\S*|emulator\S*)\s.*?(?:-avd|@)\s*(\S+)", command)
        if match:
            key = match[1]
            usage[key] = usage.get(key, 0) + size
    top = [{"name": k, "rss": v} for k, v in sorted(merged.items(), key=lambda kv: -kv[1])[:limit]]
    return usage, top


class Metrics:
    """One sampler per server. Never mutate a snapshot while a client serializes it."""
    def __init__(self):
        self._lock = threading.Lock()
        self._refresh_at = self._disk_at = 0
        self._disk = None
        self._sample = None
        self._sampled_at = None

    def sample(self):
        with self._lock:
            now = time.monotonic()
            if now < self._refresh_at:
                return self._sample, self._sampled_at
            if now >= self._disk_at:
                self._disk = shutil.disk_usage("/System/Volumes/Data" if Path("/System/Volumes/Data").exists() else "/")
                self._disk_at = now + 30
            ram = memory()
            procs = processes()
            self._refresh_at = time.monotonic() + 5
            if ram is not None and procs is not None:
                self._sampled_at = time.time()
            if ram is None:
                ram = self._sample["memory"] if self._sample else {"total": 0, "used": 0}
            if procs is None and self._sample:
                procs = self._sample["device_memory"], self._sample["top"]
            usage, top = procs or ({}, [])
            self._sample = {"memory": {**ram,
                                       "disk_total": self._disk.total, "disk_free": self._disk.free},
                            "device_memory": usage, "top": top}
            return self._sample, self._sampled_at


# --- caches -----------------------------------------------------------------
# Only these are ever deleted, and only their contents: the page cannot name a path.

CACHES = {
    "xcode-derived-data": {
        "label": "Xcode DerivedData", "paths": [HOME / "Library/Developer/Xcode/DerivedData"],
        "busy": ["xcodebuild", "Xcode"], "note": "Build products; rebuilt on the next build."},
    "xcode-device-support": {
        "label": "Xcode iOS DeviceSupport", "paths": [HOME / "Library/Developer/Xcode/iOS DeviceSupport"],
        "busy": ["Xcode"], "note": "Symbols per connected iOS version; copied again when a device connects."},
    "gradle-caches": {
        "label": "Gradle caches", "paths": [HOME / ".gradle/caches"],
        "busy": ["GradleDaemon", "gradlew", "Android Studio"],
        "note": "Downloaded dependencies; the next sync downloads them again."},
    "android-build-cache": {
        "label": "Android build cache", "paths": [HOME / ".android/cache"],
        "busy": ["Android Studio"], "note": "SDK manager and build caches."},
    "uv": {
        "label": "uv cache", "paths": [HOME / ".cache/uv"], "busy": ["uv"],
        "note": "Python wheels and builds; downloaded again on demand."},
    "npm": {
        "label": "npm cache", "paths": [HOME / ".npm/_cacache"], "busy": ["npm"],
        "note": "Package tarballs."},
    "simulators-unavailable": {
        "label": "Unavailable simulators", "paths": [], "busy": [],
        "command": ["xcrun", "simctl", "delete", "unavailable"],
        "note": "Simulators whose runtime was removed. Not a path: size is unknown."},
}

_sizes: dict[str, tuple[float, int]] = {}
_lock = threading.Lock()


def _du(path: Path) -> int:
    if not path.exists():
        return 0
    out = _out(["du", "-sk", str(path)], timeout=300).split()
    return int(out[0]) * 1024 if out and out[0].isdigit() else 0


def cache_size(key: str, max_age=300) -> int | None:
    with _lock:
        cached = _sizes.get(key)
    if cached and time.time() - cached[0] < max_age:
        return cached[1]
    spec = CACHES[key]
    if not spec["paths"]:
        return None
    size = sum(_du(p) for p in spec["paths"])
    with _lock:
        _sizes[key] = (time.time(), size)
    return size


def running(names) -> list[str]:
    found = []
    ps = _out(["ps", "-axo", "command="])
    for name in names:
        if re.search(rf"(^|/|\s){re.escape(name)}(\s|$|\.app)", ps, re.M):
            found.append(name)
    return found


def clean_cache(key: str, force=False) -> dict:
    """Delete the contents of one whitelisted cache. Refuses while its tool runs unless forced."""
    if key not in CACHES:
        raise KeyError(key)
    spec = CACHES[key]
    busy = running(spec["busy"])
    if busy and not force:
        return {"status": "busy", "processes": busy}
    if spec.get("command"):
        out = subprocess.run(spec["command"], capture_output=True, text=True)
        return {"status": "ok" if out.returncode == 0 else "failed", "freed": 0, "error": out.stderr.strip()}
    before = sum(_du(p) for p in spec["paths"])
    errors = 0
    for root in spec["paths"]:
        if not root.is_dir() or root.is_symlink():
            continue
        for child in root.iterdir():
            try:
                shutil.rmtree(child) if child.is_dir() and not child.is_symlink() else child.unlink()
            except OSError:
                errors += 1
    after = sum(_du(p) for p in spec["paths"])
    with _lock:
        _sizes[key] = (time.time(), after)
    return {"status": "ok", "freed": max(0, before - after), "errors": errors}
