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
}

// hookPlan retains shell boundaries and classification from one lexer pass.
// Both the fast path and the registry-backed check use these same predicates;
// a harmless prefix must never hide a later command or subshell.
type hookPlan struct {
	parts    []hookPart
	relevant bool
	probe    bool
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
		if len(words) != 0 && !hookDevleaseWord(words[0]) {
			part.creation, part.deviceUse = hookCreation(text), hookHasUse(text)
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
	known := make(map[string]bool, len(devices)*3)
	active := make(map[string]bool, len(devices)*3)
	for _, device := range devices {
		for _, name := range device.names() {
			known[name] = true
			if device.leased {
				active[name] = true
			}
		}
	}
	scopes := []map[string]string{{}}
	for _, part := range plan.parts {
		if len(part.words) > 0 {
			variables := scopes[len(scopes)-1]
			if reason := hookCheckPart(part, variables, active, known, devices); reason != "" {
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

func hookCheckPart(part hookPart, variables map[string]string, active, known map[string]bool, devices []hookDevice) string {
	if part.creation != "" {
		return hookCreationReason(part.creation)
	}
	if !part.deviceUse {
		return ""
	}
	idle := make(map[string]bool)
	add := func(token string) {
		if known[token] && !active[token] {
			idle[token] = true
		}
	}
	hookTokens(part.text, func(r rune) bool { return hookWordRune(r) || r == '.' || r == ':' || r == '-' }, add)
	hookVariables(part.text, func(name string) {
		if value, ok := variables[name]; ok {
			add(value)
		}
	})
	if len(idle) == 0 {
		return ""
	}
	return hookUnleased(idle, devices)
}

func hookDevleaseWord(word string) bool {
	return word[strings.LastIndexByte(word, '/')+1:] == "devlease"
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

func hookHasUse(part string) bool {
	found := false
	hookTokens(part, func(r rune) bool { return hookWordRune(r) || r == '-' }, func(token string) {
		switch token {
		case "boot", "install", "uninstall", "launch", "spawn", "terminate", "openurl", "push", "pull", "erase", "privacy",
			"run", "test", "attach", "-avd", "-destination", "--device-id", "-d", "-s", "shell", "logcat":
			found = true
		}
	})
	return found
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
