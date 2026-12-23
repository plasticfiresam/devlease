package main

import (
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"
)

func hook(event string) int {
	return hookRun(event, os.Stdin, os.Stderr, hookRegistryCheck)
}

// hookRegistryChecker is the complete registry/process boundary. It is called
// only for relevant shell commands, never while decoding or classifying input.
type hookRegistryChecker func(hookPlan) (string, error)

// hookRun fails open with a diagnostic when input or the registry is unavailable.
// A refusal returns 2; a probe reaching the CLI instead of the hook returns 1.
// Keeping all OS work behind check makes the ordinary-command path independent
// of registry state and process-query implementations on both supported systems.
func hookRun(event string, input io.Reader, stderr io.Writer, check hookRegistryChecker) int {
	if event == "probe" {
		hookDiagnostic(stderr, hookUnverifiedMessage)
		return 1
	}
	command, err := hookInput(input)
	if err != nil {
		return hookUnavailable(stderr, err)
	}
	if command == "" {
		return 0
	}
	plan := hookParse(command)
	if !plan.relevant {
		return 0
	}
	reason, err := check(plan)
	if err != nil {
		return hookUnavailable(stderr, err)
	}
	if reason != "" {
		hookDiagnostic(stderr, reason)
		return 2
	}
	return 0
}

// hookRegistryCheck opens the registry before acknowledging a probe. Other
// relevant commands reap stale leases before checking the parsed command;
// reaping may query kernel process identities but never invokes a device SDK.
func hookRegistryCheck(plan hookPlan) (reason string, err error) {
	db, err := openDB(200 * time.Millisecond)
	if err != nil {
		return "", err
	}
	defer func() {
		if closeErr := db.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}()
	if plan.probe {
		return hookVerifiedMessage, nil
	}
	if err := reap(db, 100*time.Millisecond); err != nil {
		return "", err
	}
	rows, err := db.All("SELECT d.native_id, d.name, d.kind, d.port, " +
		"(SELECT 1 FROM leases l WHERE l.device_id=d.id AND l.released_at IS NULL) AS leased " +
		"FROM devices d WHERE d.present=1")
	if err != nil {
		return "", err
	}
	devices := make([]hookDevice, len(rows))
	for i, row := range rows {
		devices[i] = hookDevice{nativeID: row.S("native_id"), name: row.S("name"), kind: row.S("kind"), port: row.I("port"), leased: row.B("leased")}
	}
	return hookCheck(plan, devices), nil
}

// hookInput ignores non-Bash tools without inspecting their tool_input shape.
// Malformed Bash input is returned to the runner's fail-open diagnostic path.
func hookInput(reader io.Reader) (string, error) {
	data, err := io.ReadAll(reader)
	if err != nil {
		return "", err
	}
	var input map[string]json.RawMessage
	if err := json.Unmarshal(data, &input); err != nil {
		return "", err
	}
	var name string
	if raw := input["tool_name"]; raw != nil {
		if err := json.Unmarshal(raw, &name); err != nil {
			return "", nil
		}
	}
	if name != "Bash" {
		return "", nil
	}
	var toolInput map[string]json.RawMessage
	if raw := input["tool_input"]; raw != nil {
		if err := json.Unmarshal(raw, &toolInput); err != nil {
			return "", err
		}
	}
	var command string
	if raw := toolInput["command"]; raw != nil {
		if err := json.Unmarshal(raw, &command); err != nil {
			return "", err
		}
	}
	return command, nil
}

// hookProbeCommand recognizes only a standalone probe, not a neighbouring or
// quoted shell command. Python-compatible whitespace includes Unicode spaces.
func hookProbeCommand(command string) bool {
	words := strings.FieldsFunc(command, hookSpace)
	if len(words) != 3 || words[1] != "hook" || words[2] != "probe" {
		return false
	}
	return hookDevleaseWord(words[0])
}
