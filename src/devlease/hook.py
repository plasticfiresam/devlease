"""PreToolUse hook: agents may not create devices or use a pool device without a lease."""
import json
import re
import shlex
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


def device_names(device):
    return {device["native_id"], device["name"]} | (
        {f"emulator-{device['port']}"} if device["port"] else set())


def unleased_message(idle, devices):
    """Use registry metadata for advice without changing which commands are denied."""
    candidates = [d for d in devices if device_names(d) & idle]
    if len(candidates) == 1:
        device = candidates[0]
        native_id, kind = device["native_id"], device["kind"]
        reason = (f"DEVICE_NOT_LEASED: {kind} device {json.dumps(device['name'])} "
                  f"(id {json.dumps(native_id)}) is not leased by anyone.")
        # An id may also be another device's name. Do not silently lease that device.
        matches = [d for d in devices if d["kind"] == kind
                   and native_id in (d["native_id"], d["name"])]
        if len(matches) == 1 and not any(ord(c) < 32 or ord(c) == 127 for c in native_id):
            hint = shlex.join(["devlease", "acquire", "--kind", kind, f"--device={native_id}",
                               "--ttl", "20m", "--boot", "--note", "device work"])
            return f"{reason} Acquire it before retrying the device command.\nNext: {hint}"
    else:
        reason = (f"DEVICE_NOT_LEASED: unleased device references {json.dumps(sorted(idle))}; "
                  "the target is ambiguous.")
    return (f"{reason} Inspect the registry, choose an unambiguous kind and device, then acquire "
            "with --ttl and --boot before retrying.\nNext: devlease status --json")


def check_command(words, variables, active_ids, pool_ids, devices):
    part = " ".join(words)
    if re.match(r"(?:\S*/)?devlease(?:\s|$)", part):
        return None
    for pattern, label in CREATE:
        if re.search(pattern, part):
            return (f"DIRECT_CREATION_FORBIDDEN: `{label}` is not allowed: "
                    "devices are created only through the pool. Inspect existing devices with "
                    "devlease status --json; if none fits, use devlease request-device --help "
                    "and supply --kind, --name, --profile, --os and --reason.")
    if USES.search(part):
        tokens = set(re.findall(r"[\w.:\-]+", part))
        tokens.update(variables.get(ref[1] or ref[2]) for ref in VARIABLE.finditer(part))
        idle = (tokens & pool_ids) - active_ids
        if idle:
            return unleased_message(idle, devices)
    return None


def check(command: str, active_ids: set, pool_ids: set, devices=()) -> str | None:
    """Return the reason to block the command, or None."""
    scopes = [{}]
    for words, separator in shell_commands(command):
        if words:
            reason = check_command(words, scopes[-1], active_ids, pool_ids, devices)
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
        con = connect(timeout=.2)
        if re.fullmatch(r"(?:\S*/)?devlease\s+hook\s+probe", command.strip()):
            print("devlease: GUARD_VERIFIED: probe intercepted by the devlease PreToolUse hook. "
                  "This is the expected probe refusal; next: acquire a lease with --boot, "
                  "then do device work and release the lease.", file=sys.stderr)
            return 2
        liveness = pool.holder_states(con, budget=.1)
        with tx(con):
            pool.reap(con, time.time(), liveness)
        active, known = set(), set()
        devices = con.execute("SELECT d.id, d.native_id, d.name, d.kind, d.port, "
                             "(SELECT 1 FROM leases l WHERE l.device_id=d.id AND l.released_at IS NULL) AS leased "
                             "FROM devices d WHERE d.present=1").fetchall()
        for d in devices:
            names = device_names(d)
            known |= names
            if d["leased"]:
                active |= names
        reason = check(command, active, known, devices)
    except Exception as e:
        print(f"devlease: REGISTRY_UNAVAILABLE: {e}. Guard check was not completed; "
              "ordinary commands remain allowed. Stop device work, restore registry access, "
              "then retry devlease status --json and the separate devlease hook probe.", file=sys.stderr)
        return 0  # a broken registry must not stop every command
    if reason:
        print(f"devlease: {reason}", file=sys.stderr)
        return 2
    return 0
