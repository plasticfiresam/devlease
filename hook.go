package main

import (
	"encoding/json"
	"io"
	"maps"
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

// Only commands known to be irrelevant can bypass a failed registry check.
// A refusal returns 2; a probe reaching the CLI instead of the hook returns 1.
// Keeping all OS work behind check makes the ordinary-command path independent
// of registry state and process-query implementations on both supported systems.
func hookRun(event string, input io.Reader, stderr io.Writer, check hookRegistryChecker) int {
	if event == "probe" {
		hookDiagnostic(stderr, hookUnverifiedMessage)
		return 1
	}
	eventData, err := hookInput(input)
	if err != nil {
		hookDiagnostic(stderr, "INVALID_HOOK_INPUT: "+err.Error())
		return 2
	}
	if eventData.Command == "" {
		return 0
	}
	plan := hookParse(eventData.Command)
	plan.session = eventData.Session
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
	rows, err := db.All(`SELECT d.native_id,d.name,d.kind,d.port,l.id AS lease,l.pid,l.pid_start,l.hook_owner
		FROM devices d LEFT JOIN leases l ON l.device_id=d.id AND l.released_at IS NULL AND l.expires_at>?
		WHERE d.present=1`, now())
	if err != nil {
		return "", err
	}
	devices := make([]hookDevice, len(rows))
	var parents map[int]string
	for i, row := range rows {
		d := hookDevice{nativeID: row.S("native_id"), name: row.S("name"), kind: row.S("kind"), port: row.I("port")}
		if row["lease"] != nil {
			d.leased = true
			if row["pid"] != nil && parents == nil {
				parents = maps.Collect(liveAncestors(200 * time.Millisecond))
			}
			d.owned = hookOwnsLease(row, plan.session, parents)
		}
		devices[i] = d
	}
	return hookCheck(plan, devices), nil
}

// Keep all available runner labels private: the single public history label
// may identify a shared launcher rather than an individual agent.
type hookOwner struct {
	Caller int    `json:"pid"`
	Start  string `json:"start"`
	Claude string `json:"claude,omitempty"`
	Codex  string `json:"codex,omitempty"`
	Orca   string `json:"orca,omitempty"`
}

func captureHookOwner(pid int) hookOwner {
	// A manual lease outlives acquire. Binding leases.pid to its caller
	// would change its lifetime, so record the caller only for the guard.
	if pid == 0 {
		pid = os.Getppid()
	}
	label := func(key string) string {
		if value := os.Getenv(key); sessionLabel.MatchString(value) {
			return value
		}
		return ""
	}
	// Missing kernel proof must not grant access or prevent eventual release.
	start, _ := ownedIdentity(pid)
	return hookOwner{
		Caller: pid, Start: start, Claude: label("CLAUDE_SESSION_ID"),
		Codex: label("CODEX_THREAD_ID"), Orca: label("ORCA_SESSION_ID"),
	}
}

// Session metadata can veto access, never grant it. An unbound manual lease
// requires the same immediate caller, not a shared ancestor of many agents.
func hookOwnsLease(row Row, session string, parents map[int]string) bool {
	var o hookOwner
	if err := json.Unmarshal([]byte(row.S("hook_owner")), &o); err != nil {
		return false
	}
	if o.Caller <= 1 || o.Start == "" || !o.matchesSession(session) {
		return false
	}
	if row["pid"] != nil {
		if row.I("pid") != o.Caller || row.S("pid_start") == "" || parents[o.Caller] != row.S("pid_start") {
			return false
		}
	} else if o.Caller != os.Getppid() {
		return false
	}
	start, err := ownedIdentity(o.Caller)
	return err == nil && start == o.Start
}

func (o hookOwner) matchesSession(session string) bool {
	if o.Orca != "" && o.Orca != os.Getenv("ORCA_SESSION_ID") ||
		o.Codex != "" && o.Codex != os.Getenv("CODEX_THREAD_ID") {
		return false
	}
	if o.Claude == "" {
		return true
	}
	current := os.Getenv("CLAUDE_SESSION_ID")
	if session == "" {
		return current == o.Claude
	}
	return session == o.Claude && (current == "" || current == o.Claude)
}

type hookEvent struct {
	Command string `json:"command"`
	Session string `json:"-"`
}

// Ignore non-Bash tools without inspecting their tool_input shape.
func hookInput(reader io.Reader) (hookEvent, error) {
	var event hookEvent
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

// hookProbeCommand recognizes only a standalone probe, not a neighbouring or
// quoted shell command. Python-compatible whitespace includes Unicode spaces.
func hookProbeCommand(command string) bool {
	words := strings.FieldsFunc(command, hookSpace)
	if len(words) != 3 || words[1] != "hook" || words[2] != "probe" {
		return false
	}
	return hookAssignmentEnd(words[0]) < 0 && hookCommandName(words[0]) == "devlease"
}
