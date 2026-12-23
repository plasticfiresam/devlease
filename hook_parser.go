package main

import (
	"maps"
	"slices"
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
	targets   []string
	creation  string
	deviceUse bool
}

func hookParse(command string) hookPlan {
	if hookProbeCommand(command) {
		return hookPlan{relevant: true, probe: true}
	}
	var plan hookPlan
	plan.parse(command, make(map[string]string))
	return plan
}

// A shell script or substitution inherits bindings but cannot change the
// caller's scope. Keep its targets on the command that actually uses them.
func (plan *hookPlan) nested(script string, prefix []string, parent map[string]string) {
	child := maps.Clone(parent)
	for i, word := range prefix {
		if hookAssignmentEnd(word) >= 0 {
			hookAssignments(prefix[i:i+1], child)
		}
	}
	plan.parse(script, child)
}

func (plan *hookPlan) parse(script string, variables map[string]string) {
	var parents []map[string]string
	hookCommands(script, func(words []string, separator byte) bool {
		if len(words) > 0 {
			part := hookPart{words: words, text: strings.Join(words, " ")}
			plan.classify(&part, variables)
			if part.creation != "" || part.deviceUse {
				hookVariables(part.text, func(name string) {
					if target, ok := variables[name]; ok {
						part.targets = append(part.targets, target)
					}
				})
				plan.parts = append(plan.parts, part)
				plan.relevant = true
			}
			hookAssignments(words, variables)
		}
		switch separator {
		case '(':
			parents = append(parents, variables)
			variables = maps.Clone(variables)
		case ')':
			if n := len(parents); n > 0 {
				variables = parents[n-1]
				parents = parents[:n-1]
			}
		}
		return true
	})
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
	for _, part := range plan.parts {
		if reason := hookCheckPart(part, blocked, devices); reason != "" {
			return reason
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

func hookCheckPart(part hookPart, blocked map[string]bool, devices []hookDevice) string {
	if part.creation != "" {
		return hookCreationReason(part.creation)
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
	for _, target := range part.targets {
		add(target)
	}
	if foreign {
		return "LEASE_NOT_OWNED: cannot verify ownership of the active device lease. " +
			"Use devlease status --json and run device work inside your own devlease run --boot."
	}
	if len(idle) == 0 {
		return ""
	}
	return hookUnleased(idle, devices)
}

func hookCommandName(word string) string {
	word = strings.Trim(word, `"'`)
	return word[strings.LastIndexByte(word, '/')+1:]
}

// Unwrap only command launchers, never arbitrary arguments that happen to name
// an SDK. Option operands and timeout's duration precede the real executable.
func hookCommandWords(words []string) []string {
	for len(words) > 0 {
		if hookAssignmentEnd(words[0]) >= 0 {
			words = words[1:]
			continue
		}
		switch words[0] {
		case "if", "then", "elif", "else", "while", "until", "do", "!", "{":
			words = words[1:]
			continue
		}
		name := hookCommandName(words[0])
		options, wrapper := hookWrapperOptions[name]
		if !wrapper {
			return words
		}
		words = hookSkipOptions(name, words[1:], options)
		if (name == "timeout" || name == "gtimeout") && len(words) > 0 {
			words = words[1:]
		}
	}
	return nil
}

// Keys are launchers; values are the options that consume another word.
var hookWrapperOptions = map[string][]string{
	"env":      {"-u", "--unset", "-C", "--chdir"},
	"sudo":     {"-u", "--user", "-g", "--group", "-h", "--host", "-p", "--prompt", "-C", "--close-from", "-T", "--command-timeout", "-R", "--chroot", "-D", "--chdir"},
	"timeout":  {"-s", "--signal", "-k", "--kill-after"},
	"gtimeout": {"-s", "--signal", "-k", "--kill-after"},
	"nice":     {"-n", "--adjustment"},
	"time":     {"-f", "--format", "-o", "--output"},
	"stdbuf":   {"-i", "--input", "-o", "--output", "-e", "--error"},
	"exec":     {"-a"},
	"xcrun":    {"--sdk", "-sdk", "--toolchain", "-toolchain"},
	"command":  nil, "nohup": nil, "setsid": nil, "fvm": nil,
}

func hookSkipOptions(name string, words, values []string) []string {
	for len(words) > 0 {
		option := strings.Trim(words[0], `"'`)
		if option == "--" {
			return words[1:]
		}
		if !strings.HasPrefix(option, "-") {
			break
		}
		words = words[1:]
		flag, _, attached := strings.Cut(option, "=")
		if name == "command" && strings.ContainsAny(flag, "vV") {
			return nil // command -v/-V reports availability without executing.
		}
		if !attached && slices.Contains(values, flag) && len(words) > 0 {
			words = words[1:]
		}
	}
	return words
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

// Classify the executable and its arguments separately. Shell scripts and
// executable substitutions are commands too; quoted search text is not.
func (plan *hookPlan) classify(part *hookPart, variables map[string]string) {
	words := part.words
	command := hookCommandWords(words)
	script := -1
	if len(command) > 0 {
		name := hookCommandName(command[0])
		switch name {
		case "devlease":
			// A substitution in a launcher or assignment runs before devlease.
			words = words[:len(words)-len(command)]
			part.text = strings.Join(words, " ")
		case "sh", "bash", "zsh", "dash", "ksh", "ash":
			if i := hookShellScript(command); i >= 0 {
				script = len(words) - len(command) + i
			}
		default:
			part.deviceUse = hookSDKUse(name, command[1:])
		}
	}
	part.creation = hookCreation(part.text)
	if script < 0 && !strings.Contains(part.text, "$(") && !strings.ContainsRune(part.text, '`') {
		return
	}
	for i, word := range words {
		// Expansions in the launcher run before temporary assignments take
		// effect. The child sees those bindings only when parsing its script.
		expanded := hookSubstitutions(word, func(body string) { plan.nested(body, nil, variables) })
		if i == script {
			plan.nested(hookShellText(expanded, variables), words[:len(words)-len(command)], variables)
		}
	}
}

// Return the script operand of -c, including combined flags such as -ec.
func hookShellScript(command []string) int {
	for i := 1; i+1 < len(command); i++ {
		flag := strings.Trim(command[i], `"'`)
		if !strings.HasPrefix(flag, "-") || flag == "--" {
			break
		}
		if !strings.HasPrefix(flag, "--") && strings.ContainsRune(flag, 'c') {
			return i + 1
		}
		if flag == "-o" || flag == "-O" {
			i++
		}
	}
	return -1
}

func hookSDKUse(name string, args []string) bool {
	switch name {
	case "adb":
		return !hookADBInfo(args)
	case "scrcpy", "ios-deploy", "ideviceinstaller", "run-ios", "run-android":
		return true
	}
	mobile := name == "flutter" || name == "xcodebuild" || name == "simctl" ||
		name == "devicectl" || name == "emulator"
	dynamic := strings.HasPrefix(name, "$")
	var operation, short, serial bool
	for _, word := range args {
		// Treat each quoted argument as a unit. A search pattern containing
		// an option is not itself an option passed to the executable.
		token, _, _ := strings.Cut(strings.Trim(word, `"'`), "=")
		switch token {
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

// Only the first adb operation can be informational. A remote shell argument
// such as --help must never exempt the device operation that precedes it.
func hookADBInfo(args []string) bool {
	for len(args) > 0 {
		arg := strings.Trim(args[0], `"'`)
		args = args[1:]
		switch arg {
		case "version", "devices", "help", "--help":
			return true
		case "-s", "-t", "-H", "-P", "-L", "--one-device":
			if len(args) > 0 {
				args = args[1:]
			}
		default:
			if !strings.HasPrefix(arg, "-") {
				return false
			}
		}
	}
	return false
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
