package devlease

import (
	"encoding/json"
	"maps"
	"os"
	"time"

	"github.com/plasticfiresam/devlease/internal/guard"
)

func hook(event string) int {
	return guard.Run(event, os.Stdin, os.Stderr, hookDevices)
}

// hookDevices opens the registry before acknowledging a probe. Other
// relevant commands reap stale leases before checking the parsed command;
// reaping may query kernel process identities but never invokes a device SDK.
func hookDevices(session string, probe bool) (devices []guard.Device, err error) {
	db, err := openDB(200 * time.Millisecond)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := db.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}()
	if probe {
		return nil, nil
	}
	if err := reap(db, 100*time.Millisecond); err != nil {
		return nil, err
	}
	rows, err := db.All(`SELECT d.native_id,d.name,d.kind,d.port,l.id AS lease,l.pid,l.pid_start,l.hook_owner
		FROM devices d LEFT JOIN leases l ON l.device_id=d.id AND l.released_at IS NULL AND l.expires_at>?
		WHERE d.present=1`, now())
	if err != nil {
		return nil, err
	}
	devices = make([]guard.Device, len(rows))
	var parents map[int]string
	for i, row := range rows {
		d := guard.Device{NativeID: row.S("native_id"), Name: row.S("name"), Kind: row.S("kind"), Port: row.I("port")}
		if row["lease"] != nil {
			d.Leased = true
			if row["pid"] != nil && parents == nil {
				parents = maps.Collect(liveAncestors(200 * time.Millisecond))
			}
			d.Owned = hookOwnsLease(row, session, parents)
		}
		devices[i] = d
	}
	return devices, nil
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
