package main

import (
	"fmt"
	"io"
	"sort"
	"strings"
)

const hookUnverifiedMessage = "GUARD_NOT_VERIFIED: probe reached the CLI; the hook did not intercept " +
	"this command. Stop device work; ask for the hook to be connected to this runner, " +
	"then retry devlease hook probe as a separate tool call."

const hookVerifiedMessage = "GUARD_VERIFIED: probe intercepted by the devlease PreToolUse hook. " +
	"This is the expected probe refusal; next: acquire a lease with --boot, " +
	"then do device work and release the lease."

// hookDiagnostic is best-effort output: a closed stderr must not change the
// guard decision or turn an ordinary shell command into a tool failure.
func hookDiagnostic(stderr io.Writer, reason string) {
	_, _ = fmt.Fprintln(stderr, "devlease: "+reason)
}

func hookUnavailable(stderr io.Writer, err error) int {
	hookDiagnostic(stderr, fmt.Sprintf("REGISTRY_UNAVAILABLE: %v. Guard check was not completed; "+
		"ordinary commands remain allowed. Stop device work, restore registry access, "+
		"then retry devlease status --json and the separate devlease hook probe.", err))
	return 0
}

func hookCreationReason(label string) string {
	return "DIRECT_CREATION_FORBIDDEN: `" + label + "` is not allowed: " +
		"devices are created only through the pool. Inspect existing devices with " +
		"devlease status --json; if none fits, use devlease request-device --help " +
		"and supply --kind, --name, --profile, --os and --reason."
}

// hookUnleased emits an executable acquire hint only when its native ID selects
// exactly one device of that kind and contains no control characters. Otherwise
// the diagnostic directs the caller to inspect the registry instead of guessing.
func hookUnleased(idle map[string]bool, devices []hookDevice) string {
	var candidate *hookDevice
	count := 0
	for i := range devices {
		for _, name := range devices[i].names() {
			if idle[name] {
				candidate = &devices[i]
				count++
				break
			}
		}
	}
	var reason string
	if count == 1 {
		d := candidate
		reason = fmt.Sprintf("DEVICE_NOT_LEASED: %s device %s (id %s) is not leased by anyone.", d.kind, hookJSON(d.name), hookJSON(d.nativeID))
		matches := 0
		for _, other := range devices {
			if other.kind == d.kind && (other.nativeID == d.nativeID || other.name == d.nativeID) {
				matches++
			}
		}
		controls := strings.ContainsFunc(d.nativeID, func(r rune) bool { return r < 32 || r == 127 })
		if matches == 1 && !controls {
			return reason + " Acquire it before retrying the device command.\nNext: devlease acquire --kind " +
				hookShellQuote(d.kind) + " " + hookShellQuote("--device="+d.nativeID) +
				" --ttl 20m --boot --note 'device work'"
		}
	} else {
		names := make([]string, 0, len(idle))
		for name := range idle {
			names = append(names, name)
		}
		sort.Strings(names)
		for i, name := range names {
			names[i] = hookJSON(name)
		}
		reason = "DEVICE_NOT_LEASED: unleased device references [" + strings.Join(names, ", ") + "]; the target is ambiguous."
	}
	return reason + " Inspect the registry, choose an unambiguous kind and device, then acquire " +
		"with --ttl and --boot before retrying.\nNext: devlease status --json"
}

// hookShellQuote produces one POSIX shell argument, including for option-looking
// IDs passed as part of --device= rather than a separate potentially unsafe word.
func hookShellQuote(s string) string {
	if s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return r > 127 || !hookNameByte(byte(r), false) && !strings.ContainsRune("@%+=:,./-", r)
	}) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// hookJSON preserves Python's ensure_ascii JSON spelling, including UTF-16
// surrogate pairs. Builder writes cannot fail, so their errors are discarded.
func hookJSON(s string) string {
	var b strings.Builder
	_ = b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			_ = b.WriteByte('\\')
			_, _ = b.WriteRune(r)
		case '\b':
			_, _ = b.WriteString(`\b`)
		case '\f':
			_, _ = b.WriteString(`\f`)
		case '\n':
			_, _ = b.WriteString(`\n`)
		case '\r':
			_, _ = b.WriteString(`\r`)
		case '\t':
			_, _ = b.WriteString(`\t`)
		default:
			if r < 32 || r >= 127 {
				if r > 0xffff {
					r -= 0x10000
					hookJSONCodeUnit(&b, 0xd800+r/0x400)
					hookJSONCodeUnit(&b, 0xdc00+r%0x400)
				} else {
					hookJSONCodeUnit(&b, r)
				}
			} else {
				_, _ = b.WriteRune(r)
			}
		}
	}
	_ = b.WriteByte('"')
	return b.String()
}

func hookJSONCodeUnit(b *strings.Builder, r rune) {
	// strings.Builder writes cannot fail; avoid fmt's per-code-unit formatting.
	const hex = "0123456789abcdef"
	_, _ = b.WriteString(`\u`)
	for shift := 12; shift >= 0; shift -= 4 {
		_ = b.WriteByte(hex[(r>>shift)&0xf])
	}
}
