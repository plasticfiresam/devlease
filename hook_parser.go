package main

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// hookDevice is the registry projection used by the pure policy check. A name,
// native ID, or Android emulator port may refer to the same device.
type hookDevice struct {
	nativeID string
	name     string
	kind     string
	port     int
	leased   bool
	owned    bool
}

// hookPlan retains shell boundaries and classification from one lexer pass.
// Both the fast path and the registry-backed check use these same predicates;
// a harmless prefix must never hide a later command or subshell.
type hookPlan struct {
	parts    []hookPart
	relevant bool
	probe    bool
	session  string
}

type hookPart struct {
	words     []string
	text      string
	separator byte
	creation  string
	deviceUse bool
}

func hookParse(command string) hookPlan {
	if hookProbeCommand(command) {
		return hookPlan{relevant: true, probe: true}
	}
	var plan hookPlan
	hookCommands(command, func(words []string, separator byte) bool {
		text := strings.Join(words, " ")
		part := hookPart{words: words, text: text, separator: separator}
		if name := hookExecutable(words); len(words) != 0 && name != "devlease" {
			part.creation, part.deviceUse = hookCreation(text), hookHasUse(name, text)
		}
		plan.relevant = plan.relevant || part.creation != "" || part.deviceUse
		plan.parts = append(plan.parts, part)
		return true
	})
	return plan
}

// hookCheck evaluates the already parsed plan without I/O. Assignments persist
// only in their shell scope; devlease itself is responsible for commands it runs.
func hookCheck(plan hookPlan, devices []hookDevice) string {
	// A permitted device must not mask a colliding name, ID or serial.
	// Each blocked alias records whether any matching device has a foreign lease.
	blocked := make(map[string]bool, len(devices)*3)
	for _, device := range devices {
		if !device.owned {
			for _, name := range device.names() {
				blocked[name] = blocked[name] || device.leased
			}
		}
	}
	scopes := []map[string]string{{}}
	for _, part := range plan.parts {
		if len(part.words) > 0 {
			variables := scopes[len(scopes)-1]
			if reason := hookCheckPart(part, variables, blocked, devices); reason != "" {
				return reason
			}
			hookAssignments(part.words, variables)
		}
		switch part.separator {
		case '(':
			parent := scopes[len(scopes)-1]
			child := make(map[string]string, len(parent))
			for key, value := range parent {
				child[key] = value
			}
			scopes = append(scopes, child)
		case ')':
			if len(scopes) > 1 {
				scopes = scopes[:len(scopes)-1]
			}
		}
	}
	return ""
}

func (d hookDevice) names() []string {
	if d.port != 0 {
		return []string{d.nativeID, d.name, "emulator-" + strconv.Itoa(d.port)}
	}
	return []string{d.nativeID, d.name}
}

func hookCheckPart(part hookPart, variables map[string]string, blocked map[string]bool, devices []hookDevice) string {
	if part.creation != "" {
		return hookCreationReason(part.creation)
	}
	if !part.deviceUse {
		return ""
	}
	idle := make(map[string]bool)
	foreign := false
	add := func(token string) {
		if leased, denied := blocked[token]; denied {
			foreign = foreign || leased
			idle[token] = true
		}
	}
	for _, word := range part.words {
		// The token scan below splits quoted display names at spaces.
		if _, value, ok := strings.Cut(word, "="); ok {
			word = value
		}
		add(strings.Trim(word, `"'`))
	}
	hookTokens(part.text, func(r rune) bool { return hookWordRune(r) || r == '.' || r == ':' || r == '-' }, add)
	hookVariables(part.text, func(name string) {
		if value, ok := variables[name]; ok {
			add(value)
		}
	})
	if foreign {
		return "LEASE_NOT_OWNED: cannot verify ownership of the active device lease. " +
			"Use devlease status --json and run device work inside your own devlease run --boot."
	}
	if len(idle) == 0 {
		return ""
	}
	return hookUnleased(idle, devices)
}

// Only the executable can exempt a devlease command. Keep the original
// words for assignment scope, including a standalone list of assignments.
func hookExecutable(words []string) string {
	for _, word := range words {
		if hookAssignmentEnd(word) >= 0 {
			// A substitution runs before the prefixed executable.
			if strings.Contains(word, "$(") || strings.ContainsRune(word, '`') {
				return ""
			}
			continue
		}
		word = strings.Trim(word, `"'`)
		name := word[strings.LastIndexByte(word, '/')+1:]
		if name != "env" && name != "command" && name != "exec" {
			return name
		}
	}
	return ""
}

func hookCreation(part string) string {
	if hookSequence(part, "simctl", "create") || hookSequence(part, "simctl", "clone") {
		return "xcrun simctl create/clone"
	}
	if hookSequence(part, "avdmanager", "create", "avd") {
		return "avdmanager create avd"
	}
	if hookSequence(part, "flutter", "emulators", "--create") {
		return "flutter emulators --create"
	}
	return ""
}

// hookSequence matches whitespace-separated words with Unicode word boundaries,
// retaining the Python guard's conservative treatment of quoted shell text.
func hookSequence(s string, words ...string) bool {
	for offset := 0; offset < len(s); {
		i := strings.Index(s[offset:], words[0])
		if i < 0 {
			return false
		}
		i += offset
		offset = i + len(words[0])
		if i > 0 {
			r, _ := utf8.DecodeLastRuneInString(s[:i])
			if hookWordRune(r) {
				continue
			}
		}
		end := offset
		match := true
		for _, word := range words[1:] {
			start := end
			for end < len(s) {
				r, size := utf8.DecodeRuneInString(s[end:])
				if !hookSpace(r) {
					break
				}
				end += size
			}
			if end == start || !strings.HasPrefix(s[end:], word) {
				match = false
				break
			}
			end += len(word)
		}
		if match && (end == len(s) || !hookWordAt(s, end)) {
			return true
		}
	}
	return false
}

// Generic verbs and short flags are common in unrelated builds. Require
// a device tool or a device-specific selector in the same shell part.
func hookHasUse(name, part string) bool {
	switch name {
	case "adb", "scrcpy", "ios-deploy", "ideviceinstaller":
		return true
	}
	// Keep argument paths intact, even when some other argument is a
	// substitution. Only executables get their directory stripped.
	for fragment := range strings.FieldsFuncSeq(part, hookCommandBoundary) {
		if hookDeviceFragment(name, fragment) {
			return true
		}
	}
	return false
}

func hookCommandBoundary(r rune) bool {
	return r == '(' || r == ')' || r == '`' || r == ';' || r == '&' || r == '|' || r == '\n'
}

func hookDeviceFragment(name, fragment string) bool {
	mobile := name == "flutter" || name == "xcodebuild" || name == "simctl" || name == "devicectl"
	dynamic := strings.HasPrefix(name, "$")
	command := true
	var operation, short, serial bool
	for token := range strings.FieldsFuncSeq(fragment, hookArgumentBoundary) {
		if command {
			token = token[strings.LastIndexByte(token, '/')+1:]
			dynamic = dynamic || strings.HasPrefix(token, "$")
		}
		command = token == "-c" || token == "-lc" || token == "sudo" || token == "xcrun"
		switch token {
		case "adb", "scrcpy", "ios-deploy", "ideviceinstaller", "simctl", "flutter", "xcodebuild", "emulator", "devicectl":
			mobile = true
		case "run-ios", "run-android", "-avd", "-destination", "--device-id", "--udid", "--device":
			return true
		case "-d", "-s":
			short = true
		case "boot", "shutdown", "install", "uninstall", "launch", "spawn", "terminate", "openurl",
			"push", "pull", "erase", "privacy", "run", "test", "drive", "attach", "shell", "logcat":
			operation = true
		default:
			serial = serial || strings.HasPrefix(token, "emulator-")
		}
	}
	return mobile && (operation || short) || short && (serial || dynamic)
}

func hookArgumentBoundary(r rune) bool {
	return !hookWordRune(r) && r != '-' && r != '/' && r != '.' && r != '$'
}

// hookAssignments records persistent assignments, not temporary command prefixes.
// Single quotes remain literal; a whole-value variable reference is resolved
// against the current scope without executing or expanding shell expressions.
func hookAssignments(words []string, variables map[string]string) {
	exporting := words[0] == "export"
	if exporting {
		words = words[1:]
	}
	if !exporting {
		for _, word := range words {
			if hookAssignmentEnd(word) < 0 {
				return
			}
		}
	}
	for _, word := range words {
		i := hookAssignmentEnd(word)
		if i < 0 {
			continue
		}
		variables[word[:i]] = hookAssignmentValue(word[i+1:], variables)
	}
}

func hookAssignmentValue(value string, variables map[string]string) string {
	if len(value) > 0 && value[0] == '\'' && value[len(value)-1] == '\'' {
		if len(value) == 1 {
			return ""
		}
		return value[1 : len(value)-1]
	}
	if len(value) > 0 && value[0] == '"' && value[len(value)-1] == '"' {
		if len(value) == 1 {
			return ""
		}
		value = value[1 : len(value)-1]
	}
	if name, end := hookVariable(value, 0); name != "" && end == len(value) {
		return variables[name]
	}
	return value
}
