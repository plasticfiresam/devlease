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
    + CAT_DOCUMENT + r"""|'[^']*'|"(?:\\.|[^"$`\\])*"))(?=$|[ \t\n;&|()<>])"""
    r"|(?P<ignore>[ \t]+|\\\n|#[^\n]*)"
    r"|[<>]&|&>>?|[<>]+|(?P<separator>&&|\|\||[;&|()\n])"
    # Consume a whole word, including quoted and escaped pieces. An embedded # stays in the word.
    r"""|(?:'[^']*'|"(?:\\.|[^"\\])*"|\\.|[^ \t\n;&|()<>'"\\])+|.""",
    re.DOTALL,
)
ASSIGNMENT = re.compile(r"([a-zA-Z_][a-zA-Z_0-9]*)=(.*)", re.DOTALL)
VARIABLE = re.compile(r"\$(?:\{([a-zA-Z_][a-zA-Z_0-9]*)\}|([a-zA-Z_][a-zA-Z_0-9]*))")


def shell_commands(command: str):
    """Yield the words of each simple command and the operator that follows it."""
    words = []
    for token in SHELL_SYNTAX.finditer(command):
        if token["separator"]:
            yield words, token[0]
            words = []
        elif token["text"] and words[:3] in (["glab", "mr", "create"], ["gh", "pr", "create"]):
            continue  # the literal description cannot drive a device
        elif not token["ignore"]:
            words.append(token[0])
    yield words, ""


def record_assignments(words, variables):
    """Only standalone assignments and explicit exports survive a simple command."""
    exporting = words[:1] == ["export"]
    bindings = []
    for word in words[1:] if exporting else words:
        binding = ASSIGNMENT.fullmatch(word)
        if binding:
            bindings.append(binding.groups())
        elif not exporting:
            return  # a command name: preceding assignments are temporary, later words are arguments

    for name, value in bindings:
        if value.startswith("'") and value.endswith("'"):
            variables[name] = value[1:-1]
            continue
        if value.startswith('"') and value.endswith('"'):
            value = value[1:-1]
        ref = VARIABLE.fullmatch(value)
        variables[name] = variables.get(ref[1] or ref[2], "") if ref else value


def check_command(words, variables, active_ids, pool_ids):
    part = " ".join(words)
    if re.match(r"(?:\S*/)?devlease(?:\s|$)", part):
        return None
    for pattern, label in CREATE:
        if re.search(pattern, part):
            return f"`{label}` is not allowed: devices are created only through the pool. {HELP}"
    if USES.search(part):
        tokens = set(re.findall(r"[\w.:\-]+", part))
        tokens.update(variables.get(ref[1] or ref[2]) for ref in VARIABLE.finditer(part))
        idle = (tokens & pool_ids) - active_ids
        if idle:
            return f"{sorted(idle)[0]} is not leased by anyone. {HELP}"
    return None


def check(command: str, active_ids: set, pool_ids: set) -> str | None:
    """Return the reason to block the command, or None."""
    scopes = [{}]
    for words, separator in shell_commands(command):
        if words:
            reason = check_command(words, scopes[-1], active_ids, pool_ids)
            if reason:
                return reason
            record_assignments(words, scopes[-1])
        if separator == "(":
            scopes.append(scopes[-1].copy())
        elif separator == ")" and len(scopes) > 1:
            scopes.pop()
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
