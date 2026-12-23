package devlease

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"time"
	"unicode"
	"unicode/utf8"
)

var sessionLabel = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,160}$`)

func launchContext() Row {
	cwd, _ := os.Getwd()
	// Getwd may preserve a symlink from PWD; Python's Path.cwd uses the OS path.
	if physical, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = physical
	}
	var project any
	for path := cwd; path != ""; path = filepath.Dir(path) {
		if _, err := os.Stat(filepath.Join(path, ".git")); err == nil {
			project = path
			break
		}
		if filepath.Dir(path) == path {
			break
		}
	}
	_, start, _, ok := processInfo(os.Getpid(), 200*time.Millisecond)
	var pidStart any
	if ok {
		pidStart = start
	}
	context := Row{
		"cwd": cwd, "project": project, "worktree": nil,
		"session_id": nil, "session_source": nil,
		"pid": os.Getpid(), "pid_start": pidStart,
	}
	for _, key := range []string{"ORCA_SESSION_ID", "CODEX_THREAD_ID", "CLAUDE_SESSION_ID"} {
		if value := os.Getenv(key); sessionLabel.MatchString(value) {
			context["session_id"], context["session_source"] = value, key
			break
		}
	}
	if value := os.Getenv("ORCA_WORKTREE_ID"); value != "" && utf8.ValidString(value) && utf8.RuneCountInString(value) <= 1024 {
		printable := true
		for _, character := range value {
			if !unicode.IsPrint(character) {
				printable = false
				break
			}
		}
		if printable {
			context["worktree"] = value
		}
	}
	return context
}

// event shares its caller's transaction and stores only structured lifecycle facts.
func event(db *DB, id int, name string, extra Row) error {
	at := extra["at"]
	if at == nil {
		at = now()
	}
	_, err := db.Exec("INSERT INTO lease_events(lease_id,at,event,shutdown,run_id,source) VALUES(?,?,?,?,?,?)",
		id, at, name, extra["shutdown"], extra["run_id"], extra["source"])
	return err
}

func runCreated(db *DB, id int, borrowed bool) (int, error) {
	context, err := json.Marshal(launchContext())
	if err != nil {
		return 0, err
	}
	var runID int
	err = db.Tx(func() error {
		result, err := db.Exec("INSERT INTO lease_runs(lease_id,borrowed,context,created_at) VALUES(?,?,?,?)",
			id, borrowed, string(context), now())
		if err != nil {
			return err
		}
		inserted, err := result.LastInsertId()
		if err != nil {
			return err
		}
		runID = int(inserted)
		return event(db, id, "run-created", Row{"run_id": runID})
	})
	// SQLite may reuse a rolled-back ID. Only a committed run can be finalized.
	if err != nil {
		return 0, err
	}
	return runID, nil
}

// runFinished records the first observed outcome and its event atomically.
// Losing the observer is not evidence that the command succeeded.
func runFinished(db *DB, runID int, outcome *RunOutcome) error {
	if outcome == nil {
		outcome = &RunOutcome{Reason: "unknown"}
	}
	return db.Tx(func() error {
		row, err := db.One("SELECT lease_id,finished_at FROM lease_runs WHERE id=?", runID)
		if err != nil {
			return err
		}
		if row == nil {
			return fmt.Errorf("run %d not found", runID)
		}
		if row["finished_at"] != nil {
			return nil
		}
		_, err = db.Exec("UPDATE lease_runs SET started_at=?,finished_at=?,runtime_seconds=?,reason=?,exit_code=?,signal=? WHERE id=?",
			outcome.StartedAt, now(), outcome.RuntimeSeconds, outcome.Reason, outcome.ExitCode, outcome.Signal, runID)
		if err != nil {
			return err
		}
		return event(db, row.I("lease_id"), "run-finished", Row{"run_id": runID})
	})
}

// history reads leases and their children from one snapshot. Liveness is a
// separate best-effort observation, not historical evidence of a past state.
func history(db *DB, limit int) ([]Row, error) {
	var leases []Row
	runsByLease := make(map[int][]Row)
	eventsByLease := make(map[int][]Row)
	err := db.Snapshot(func() error {
		var err error
		leases, err = db.All("SELECT l.*,d.name,d.kind,d.native_id FROM leases l JOIN devices d ON d.id=l.device_id ORDER BY l.id DESC LIMIT ?", limit)
		if err != nil || len(leases) == 0 {
			return err
		}
		// The newest lease IDs form a lower bound usable by both child indexes.
		oldest := leases[len(leases)-1].I("id")
		runs, err := db.All("SELECT * FROM lease_runs WHERE lease_id>=? ORDER BY lease_id,id", oldest)
		if err != nil {
			return err
		}
		for _, run := range runs {
			id := run.I("lease_id")
			runsByLease[id] = append(runsByLease[id], run)
		}
		events, err := db.All("SELECT lease_id,id,at,event,shutdown,run_id FROM lease_events WHERE lease_id>=? ORDER BY lease_id,id", oldest)
		if err != nil {
			return err
		}
		for _, entry := range events {
			id := entry.I("lease_id")
			delete(entry, "lease_id")
			eventsByLease[id] = append(eventsByLease[id], entry)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return historyRecords(leases, runsByLease, eventsByLease)
}

func historyRecords(leases []Row, runsByLease, eventsByLease map[int][]Row) ([]Row, error) {
	// OS observations must not extend the registry's read snapshot.
	at, deadline := now(), time.Now().Add(time.Second)
	liveness := func(pid int, start string) string {
		remaining := time.Until(deadline)
		if pid == 0 || remaining <= 0 {
			return "unknown"
		}
		return alive(pid, start, min(200*time.Millisecond, remaining))
	}
	decodeContext := func(text string) (Row, error) {
		var context Row
		if err := json.Unmarshal([]byte(text), &context); err != nil {
			return nil, err
		}
		if len(context) != 0 {
			context["liveness"] = liveness(context.I("pid"), context.S("pid_start"))
		}
		return context, nil
	}
	records := make([]Row, 0, len(leases))
	for _, lease := range leases {
		var context any
		if text := lease.S("context"); text != "" {
			decoded, err := decodeContext(text)
			if err != nil {
				return nil, err
			}
			if decoded != nil {
				context = decoded
			}
		}
		id := lease.I("id")
		runs := runsByLease[id]
		if runs == nil {
			runs = []Row{}
		}
		var runtime any
		ownerRunFound := false
		for _, run := range runs {
			decoded, err := decodeContext(run.S("context"))
			if err != nil {
				return nil, err
			}
			run["context"] = decoded
			borrowed := run.B("borrowed")
			run["borrowed"] = borrowed
			if run.S("reason") == "" {
				run["reason"] = "unknown"
			}
			if !borrowed && !ownerRunFound {
				runtime, ownerRunFound = run["runtime_seconds"], true
			}
		}
		end := lease.F("released_at")
		if end == 0 {
			end = at
		}
		events := eventsByLease[id]
		if events == nil {
			events = []Row{}
		}
		records = append(records, Row{
			"id": lease["id"], "holder": lease["holder"], "name": lease["name"],
			"kind": lease["kind"], "native_id": lease["native_id"],
			"acquired_at": lease["acquired_at"], "expires_at": lease["expires_at"],
			"released_at": lease["released_at"], "end_reason": lease["end_reason"],
			"wait_seconds": lease["wait_seconds"], "runtime_seconds": runtime,
			"runs": runs, "lease_seconds": math.Max(0, end-lease.F("acquired_at")),
			"context": context, "owner_pid": lease["pid"],
			"owner_liveness":  liveness(lease.I("pid"), lease.S("pid_start")),
			"cleanup_pending": lease.B("cleanup_pending"), "events": events,
		})
	}
	return records, nil
}
