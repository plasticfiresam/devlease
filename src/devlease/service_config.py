"""Live per-user service settings, separate from the registry's SQLite limits.

The runtime has no YAML dependency. The supported subset is a flat mapping of
known keys to decimal integers, with blank lines and ``#`` comments. Each
consumer reads its own setting when it needs it, so editing the file does not
require restarting the service or rebuilding a dashboard.
"""
import re
from pathlib import Path


_KEYS = {"idle_shutdown_minutes", "memory_refresh_seconds"}


def _integer(key: str, *, default: int, minimum: int) -> int:
    """Read one setting from the current user's ``~/.devlease/config.yaml``.

    Return the default for a missing file or key. Validate only the requested
    value so a bad memory interval cannot cancel a valid idle policy, or vice
    versa. Reject unknown keys and malformed mappings rather than silently
    applying a default to a misspelled shutdown setting. Duplicate occurrences
    of the requested key are ambiguous, even if they have the same value.

    Raise ValueError for unsupported syntax or an out-of-range value, and
    propagate read errors other than a missing file to the caller's policy.
    """
    path = Path.home() / ".devlease" / "config.yaml"
    try:
        text = path.read_text(encoding="utf-8")
    except FileNotFoundError:
        return default
    value = None
    for line in text.splitlines():
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        name, sep, raw = line.partition(":")
        if not sep or name not in _KEYS:
            raise ValueError(f"{path}: expected idle_shutdown_minutes or memory_refresh_seconds")
        if name != key:
            continue
        match = re.fullmatch(r"\s+([0-9]+)(?:\s+#.*)?", raw)
        if not match or value is not None:
            raise ValueError(f"{path}: expected one {key}: <integer >= {minimum}>")
        value = int(match[1])
        if value < minimum:
            raise ValueError(f"{path}: {key} must be >= {minimum}")
    return default if value is None else value


def idle_shutdown_seconds() -> int:
    """Return the unleased runtime threshold in seconds, or zero to disable it.

    The file stores whole minutes (default 60). Errors deliberately propagate:
    the discovery worker must skip shutdown rather than guess the user's policy.
    """
    return _integer("idle_shutdown_minutes", default=60, minimum=0) * 60


def memory_refresh_seconds() -> int:
    """Return the minimum time between dashboard memory samples, in seconds.

    A missing, unreadable or invalid setting uses the original five-second
    interval. Registry reads must remain available even during a config edit;
    zero is not a request to run host commands for every concurrent reader.
    """
    try:
        return _integer("memory_refresh_seconds", default=5, minimum=1)
    except (OSError, ValueError):
        return 5
