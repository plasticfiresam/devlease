// Package guard checks Bash tool events against the caller's device leases.
// It parses command text without running a shell or accessing the registry.
package guard

import (
	"encoding/json"
	"io"
	"strings"
)

// Lookup returns the pool with ownership resolved for the caller's session.
// A probe only requires confirming that the registry opens successfully.
type Lookup func(session string, probe bool) ([]Device, error)

// Run checks a hook event and returns its exit code. Commands unrelated to
// devices never call lookup, even when the registry is unavailable.
func Run(event string, input io.Reader, stderr io.Writer, lookup Lookup) int {
	if event == "probe" {
		diagnostic(stderr, unverifiedMessage)
		return 1
	}
	eventData, err := decodeInput(input)
	if err != nil {
		diagnostic(stderr, "INVALID_HOOK_INPUT: "+err.Error())
		return 2
	}
	if eventData.Command == "" {
		return 0
	}
	plan := parseCommand(eventData.Command)
	if !plan.relevant {
		return 0
	}
	devices, err := lookup(eventData.Session, plan.probe)
	if err != nil {
		return unavailable(stderr, err)
	}
	if plan.probe {
		diagnostic(stderr, verifiedMessage)
		return 2
	}
	if reason := checkPlan(plan, devices); reason != "" {
		diagnostic(stderr, reason)
		return 2
	}
	return 0
}

type toolEvent struct {
	Command string `json:"command"`
	Session string `json:"-"`
}

// Ignore non-Bash tools without inspecting their tool_input shape.
func decodeInput(reader io.Reader) (toolEvent, error) {
	var event toolEvent
	data, err := io.ReadAll(reader)
	if err != nil {
		return event, err
	}
	var input struct {
		Tool    string          `json:"tool_name"`
		Session string          `json:"session_id"`
		Input   json.RawMessage `json:"tool_input"`
	}
	if err := json.Unmarshal(data, &input); err != nil {
		return event, err
	}
	if input.Tool != "Bash" || input.Input == nil {
		return event, nil
	}
	event.Session = input.Session
	err = json.Unmarshal(input.Input, &event)
	return event, err
}

// probeCommand recognizes only a standalone probe, not a neighbouring or
// quoted shell command. Python-compatible whitespace includes Unicode spaces.
func probeCommand(command string) bool {
	words := strings.FieldsFunc(command, space)
	if len(words) != 3 || words[1] != "hook" || words[2] != "probe" {
		return false
	}
	return assignmentEnd(words[0]) < 0 && commandName(words[0]) == "devlease"
}
