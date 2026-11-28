"""PreToolUse hook: agents may not create devices or use a pool device without a lease."""
import json
import re
import sys
import time

CREATE = [
    (r"\bsimctl\s+(create|clone)\b", "xcrun simctl create/clone"),
    (r"\bavdmanager\s+create\s+avd\b", "avdmanager create avd"),
    (r"\bflutter\s+emulators\s+--create\b", "flutter emulators --create"),
]
# Words that mean the command drives a device; list, shutdown and delete stay allowed.
USES = re.compile(r"(?<![\w-])(boot|install|uninstall|launch|spawn|terminate|openurl|push|pull|erase|privacy|"
                  r"run|test|attach|-avd|-destination|--device-id|-d|-s|shell|logcat)(?![\w-])")
HELP = ("Ask for a lease instead: devlease acquire --kind ios|android --ttl 20m --note \"<task>\"; "
        "need a device that is not in the pool: devlease request-device. See the devlease skill.")

# Literal arguments to an MR/PR text option. A quoted heredoc delimiter disables expansion
# inside the document; an ordinary "$(command)" argument must still be checked.
CAT_DOCUMENT = (
    r'''"\$\(cat[ \t]+<<[ \t]*(?P<quote>['"])(?P<tag>\w+)(?P=quote)[ \t]*\n'''
    r"(?:(?!(?P=tag)\n)[^\n]*\n)*(?P=tag)\n[ \t]*\)\""
)
SHELL_SYNTAX = re.compile(
    r"(?P<text>(?<!\S)--(?:description|body|title)[ \t]+(?:"
    + CAT_DOCUMENT + r"""|'[^']*'|"(?:\\.|[^"$`\\])*"))"""
    r"""|'[^']*'|"(?:\\.|[^"\\])*"|\\.|[<>]&|&>>?|(?P<separator>&&|\|\||[;&|()\n])""",
    re.DOTALL,
)
MR_CREATE = re.compile(r"\s*(?:glab\s+mr|gh\s+pr)\s+create\b")


def shell_commands(command: str):
    """Split at shell operators outside quotes; keep unknown command text for inspection."""
    parts = []
    end = 0
    for token in SHELL_SYNTAX.finditer(command):
        parts.append(command[end:token.start()])
        end = token.end()
        if token["separator"]:
            yield "".join(parts).strip()
            parts.clear()
        elif token["text"] and MR_CREATE.match("".join(parts)):
            parts.append(" ")  # the literal description cannot drive a device
        else:
            parts.append(token[0])
    parts.append(command[end:])
    yield "".join(parts).strip()


def check(command: str, active_ids: set, pool_ids: set) -> str | None:
    """Return the reason to block the command, or None."""
    assignments = {}
    for part in shell_commands(command):
        if re.match(r"(?:\S*/)?devlease(?:\s|$)", part):
            continue
        for pattern, label in CREATE:
            if re.search(pattern, part):
                return f"`{label}` is not allowed: devices are created only through the pool. {HELP}"
        # Agents often put the literal serial in a variable before invoking adb.
        for name, value in re.findall(r"""(?:^|\s)(\w+)=['"]?([\w.:\-]+)['"]?(?=\s|$)""", part):
            assignments[name] = value
        if USES.search(part):
            tokens = set(re.findall(r"[\w.:\-]+", part))
            tokens.update(assignments.get(name) for name in re.findall(r"\$\{?(\w+)", part))
            idle = (tokens & pool_ids) - active_ids
            if idle:
                return f"{sorted(idle)[0]} is not leased by anyone. {HELP}"
    return None


def main() -> int:
    try:
        event = json.load(sys.stdin)
        if event.get("tool_name") != "Bash":
            return 0
        command = (event.get("tool_input") or {}).get("command", "")
        if not command:
            return 0
        from . import pool
        from .db import connect, tx
        con = connect()
        if re.fullmatch(r"(?:\S*/)?devlease\s+hook\s+probe", command.strip()):
            print("devlease: probe intercepted by the devlease PreToolUse hook", file=sys.stderr)
            return 2
        with tx(con):
            ended = pool.reap(con, time.time())
        pool.shutdown_all(ended)
        active, known = set(), set()
        for d in con.execute("SELECT d.id, d.native_id, d.name, d.kind, d.port, "
                             "(SELECT 1 FROM leases l WHERE l.device_id=d.id AND l.released_at IS NULL) AS leased "
                             "FROM devices d WHERE d.present=1"):
            names = {d["native_id"], d["name"]} | ({f"emulator-{d['port']}"} if d["port"] else set())
            known |= names
            if d["leased"]:
                active |= names
        reason = check(command, active, known)
    except Exception:
        return 0  # a broken registry must not stop every command
    if reason:
        print(f"devlease: {reason}", file=sys.stderr)
        return 2
    return 0
