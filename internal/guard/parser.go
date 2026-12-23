package guard

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Device is the registry projection used by the pure policy check. A name,
// native ID, or Android emulator port may refer to the same device.
type Device struct {
	NativeID string
	Name     string
	Kind     string
	Port     int
	Leased   bool
	Owned    bool
}

// commandPlan retains shell boundaries and classification from one lexer pass.
// Both the fast path and the registry-backed check use these same predicates;
// a harmless prefix must never hide a later command or subshell.
type commandPlan struct {
	parts    []commandPart
	relevant bool
	probe    bool
}

type commandPart struct {
	words     []string
	text      string
	targets   []string
	creation  string
	deviceUse bool
}

func parseCommand(command string) commandPlan {
	if probeCommand(command) {
		return commandPlan{relevant: true, probe: true}
	}
	var plan commandPlan
	plan.parse(command, make(map[string]string))
	return plan
}

// A shell script or substitution inherits bindings but cannot change the
// caller's scope. Keep its targets on the command that actually uses them.
func (plan *commandPlan) nested(script string, prefix []string, parent map[string]string) {
	child := maps.Clone(parent)
	for i, word := range prefix {
		if assignmentEnd(word) >= 0 {
			assignments(prefix[i:i+1], child)
		}
	}
	plan.parse(script, child)
}

func (plan *commandPlan) parse(script string, variables map[string]string) {
	var parents []map[string]string
	commands(script, func(words []string, separator byte) bool {
		if len(words) > 0 {
			part := commandPart{words: words, text: strings.Join(words, " ")}
			plan.classify(&part, variables)
			if part.creation != "" || part.deviceUse {
				visitVariables(part.text, func(name string) {
					if target, ok := variables[name]; ok {
						part.targets = append(part.targets, target)
					}
				})
				plan.parts = append(plan.parts, part)
				plan.relevant = true
			}
			assignments(words, variables)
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

// checkPlan evaluates the already parsed plan without I/O. Assignments persist
// only in their shell scope; devlease itself is responsible for commands it runs.
func checkPlan(plan commandPlan, devices []Device) string {
	// A permitted device must not mask a colliding name, ID or serial.
	// Each blocked alias records whether any matching device has a foreign lease.
	blocked := make(map[string]bool, len(devices)*3)
	for _, device := range devices {
		if !device.Owned {
			for _, name := range device.names() {
				blocked[name] = blocked[name] || device.Leased
			}
		}
	}
	for _, part := range plan.parts {
		if reason := checkPart(part, blocked, devices); reason != "" {
			return reason
		}
	}
	return ""
}

func (d Device) names() []string {
	if d.Port != 0 {
		return []string{d.NativeID, d.Name, "emulator-" + strconv.Itoa(d.Port)}
	}
	return []string{d.NativeID, d.Name}
}

func checkPart(part commandPart, blocked map[string]bool, devices []Device) string {
	if part.creation != "" {
		return creationReason(part.creation)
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
	tokens(part.text, func(r rune) bool { return wordRune(r) || r == '.' || r == ':' || r == '-' }, add)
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
	return unleased(idle, devices)
}

func commandName(word string) string {
	word = strings.Trim(word, `"'`)
	return word[strings.LastIndexByte(word, '/')+1:]
}

// Unwrap only command launchers, never arbitrary arguments that happen to name
// an SDK. Option operands and timeout's duration precede the real executable.
func commandWords(words []string) []string {
	for len(words) > 0 {
		if assignmentEnd(words[0]) >= 0 {
			words = words[1:]
			continue
		}
		switch words[0] {
		case "if", "then", "elif", "else", "while", "until", "do", "!", "{":
			words = words[1:]
			continue
		}
		name := commandName(words[0])
		options, wrapper := wrapperOptions[name]
		if !wrapper {
			return words
		}
		words = skipOptions(name, words[1:], options)
		if (name == "timeout" || name == "gtimeout") && len(words) > 0 {
			words = words[1:]
		}
	}
	return nil
}

// Keys are launchers; values are the options that consume another word.
var wrapperOptions = map[string][]string{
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

func skipOptions(name string, words, values []string) []string {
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

func creation(part string) string {
	if sequence(part, "simctl", "create") || sequence(part, "simctl", "clone") {
		return "xcrun simctl create/clone"
	}
	if sequence(part, "avdmanager", "create", "avd") {
		return "avdmanager create avd"
	}
	if sequence(part, "flutter", "emulators", "--create") {
		return "flutter emulators --create"
	}
	return ""
}

// sequence matches whitespace-separated words with Unicode word boundaries,
// retaining the Python guard's conservative treatment of quoted shell text.
func sequence(s string, words ...string) bool {
	for offset := 0; offset < len(s); {
		i := strings.Index(s[offset:], words[0])
		if i < 0 {
			return false
		}
		i += offset
		offset = i + len(words[0])
		if i > 0 {
			r, _ := utf8.DecodeLastRuneInString(s[:i])
			if wordRune(r) {
				continue
			}
		}
		end := offset
		match := true
		for _, word := range words[1:] {
			start := end
			for end < len(s) {
				r, size := utf8.DecodeRuneInString(s[end:])
				if !space(r) {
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
		if match && (end == len(s) || !wordAt(s, end)) {
			return true
		}
	}
	return false
}

// Classify the executable and its arguments separately. Shell scripts and
// executable substitutions are commands too; quoted search text is not.
func (plan *commandPlan) classify(part *commandPart, variables map[string]string) {
	words := part.words
	command := commandWords(words)
	script := -1
	if len(command) > 0 {
		name := commandName(command[0])
		switch name {
		case "devlease":
			// A substitution in a launcher or assignment runs before devlease.
			words = words[:len(words)-len(command)]
			part.text = strings.Join(words, " ")
		case "sh", "bash", "zsh", "dash", "ksh", "ash":
			if i := shellScript(command); i >= 0 {
				script = len(words) - len(command) + i
			}
		default:
			part.deviceUse = sdkUse(name, command[1:])
		}
	}
	part.creation = creation(part.text)
	if script < 0 && !strings.Contains(part.text, "$(") && !strings.ContainsRune(part.text, '`') {
		return
	}
	for i, word := range words {
		// Expansions in the launcher run before temporary assignments take
		// effect. The child sees those bindings only when parsing its script.
		expanded := substitutions(word, func(body string) { plan.nested(body, nil, variables) })
		if i == script {
			plan.nested(shellText(expanded, variables), words[:len(words)-len(command)], variables)
		}
	}
}

// Return the script operand of -c, including combined flags such as -ec.
func shellScript(command []string) int {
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

func sdkUse(name string, args []string) bool {
	switch name {
	case "adb":
		return !adbInfo(args)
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
func adbInfo(args []string) bool {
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

// assignments records persistent assignments, not temporary command prefixes.
// Single quotes remain literal; a whole-value variable reference is resolved
// against the current scope without executing or expanding shell expressions.
func assignments(words []string, variables map[string]string) {
	exporting := words[0] == "export"
	if exporting {
		words = words[1:]
	}
	if !exporting {
		for _, word := range words {
			if assignmentEnd(word) < 0 {
				return
			}
		}
	}
	for _, word := range words {
		i := assignmentEnd(word)
		if i < 0 {
			continue
		}
		variables[word[:i]] = assignmentValue(word[i+1:], variables)
	}
}

func assignmentValue(value string, variables map[string]string) string {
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
	if name, end := variable(value, 0); name != "" && end == len(value) {
		return variables[name]
	}
	return value
}
