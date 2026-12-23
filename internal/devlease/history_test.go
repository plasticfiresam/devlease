package devlease

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

func historyTestDB(t *testing.T) *DB {
	t.Helper()
	t.Setenv("DEVLEASE_DIR", t.TempDir())
	db, err := openDB(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	historyTestExec(t, db, "INSERT INTO devices(id,kind,native_id,name,profile) VALUES(1,'ios','test','Test device','phone')")
	return db
}

func historyTestExec(t *testing.T, db *DB, query string, args ...any) {
	t.Helper()
	if err := db.Tx(func() error {
		_, err := db.Exec(query, args...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestLaunchContextValidatesLabelsAndFindsNearestGitEntry(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(root, "project")
	cwd := filepath.Join(project, "nested")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".git"), []byte("gitdir: elsewhere"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	t.Setenv("ORCA_SESSION_ID", "invalid session")
	t.Setenv("CODEX_THREAD_ID", "codex-thread:1")
	t.Setenv("CLAUDE_SESSION_ID", "claude-session")
	t.Setenv("ORCA_WORKTREE_ID", strings.Repeat("界", 1024))
	t.Setenv("PRIVATE_API_KEY", "not-context")
	context := launchContext()
	if context.S("project") != project || context.S("cwd") != cwd {
		t.Fatalf("wrong project context: %#v", context)
	}
	if context.S("session_id") != "codex-thread:1" || context.S("session_source") != "CODEX_THREAD_ID" {
		t.Fatalf("invalid label shadowed a valid session: %#v", context)
	}
	if context.S("worktree") != strings.Repeat("界", 1024) {
		t.Fatal("worktree length must count characters, not UTF-8 bytes")
	}
	if context.I("pid") != os.Getpid() {
		t.Fatalf("wrong invocation PID: %#v", context)
	}
	encoded, err := json.Marshal(context)
	if err != nil || strings.Contains(string(encoded), "not-context") {
		t.Fatalf("context leaked unrelated environment: %s, %v", encoded, err)
	}
	for _, value := range []string{"line\nbreak", "non\u00a0breaking", strings.Repeat("x", 1025)} {
		t.Setenv("ORCA_WORKTREE_ID", value)
		if launchContext()["worktree"] != nil {
			t.Fatalf("accepted invalid worktree label %q", value)
		}
	}
}

func TestHistoryPreservesUnknownLegacyFactsAndNilOwner(t *testing.T) {
	db := historyTestDB(t)
	historyTestExec(t, db, "INSERT INTO leases(id,device_id,holder,note,acquired_at,expires_at,released_at,end_reason) VALUES(1,1,'legacy','PRIVATE-NOTE',100,200,150,'released')")
	historyTestExec(t, db, "INSERT INTO leases(id,device_id,holder,acquired_at,expires_at) VALUES(2,1,'active',100,99999999999)")
	records, err := history(db, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 || records[0].I("id") != 2 {
		t.Fatalf("history is not newest first: %#v", records)
	}
	old := records[1]
	for _, key := range []string{"context", "wait_seconds", "runtime_seconds", "owner_pid"} {
		if old[key] != nil {
			t.Fatalf("unknown %s was invented: %#v", key, old)
		}
	}
	if old.S("owner_liveness") != "unknown" || old.F("lease_seconds") != 50 {
		t.Fatalf("wrong legacy observations: %#v", old)
	}
	encoded, err := json.Marshal(old)
	if err != nil || strings.Contains(string(encoded), "PRIVATE-NOTE") || !strings.Contains(string(encoded), `"events":[]`) || !strings.Contains(string(encoded), `"runs":[]`) {
		t.Fatalf("wrong legacy history JSON: %s, %v", encoded, err)
	}
	if records[0]["released_at"] != nil || records[0]["end_reason"] != nil {
		t.Fatalf("read mutated the active lease: %#v", records[0])
	}
	again, err := history(db, 100)
	if err != nil || !reflect.DeepEqual(old, again[1]) {
		t.Fatalf("stored history changed on read: %#v, %v", again, err)
	}
	limited, err := history(db, 1)
	if err != nil || len(limited) != 1 || limited[0].I("id") != 2 {
		t.Fatalf("history limit ignored: %#v, %v", limited, err)
	}
}

func TestHistoryConcurrentReleaseCannotMixLeaseAndEventSnapshots(t *testing.T) {
	db := historyTestDB(t)
	historyTestExec(t, db, "INSERT INTO leases(id,device_id,holder,acquired_at,expires_at) VALUES(1,1,'active',100,99999999999)")
	writer, err := openDB(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	// Commit on a separate connection after the lease SELECT but before
	// SQLite prepares the first child query. No sleeps or test-only code paths.
	once := false
	var writeErr error
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	err = conn.Raw(func(driver any) error {
		driver.(*sqlite3.SQLiteConn).RegisterAuthorizer(func(action int, table, column, database string) int {
			if !once && action == sqlite3.SQLITE_READ && table == "lease_runs" {
				once = true
				writeErr = writer.Tx(func() error {
					if _, err := writer.Exec("UPDATE leases SET released_at=150 WHERE id=1"); err != nil {
						return err
					}
					return event(writer, 1, "released", Row{"at": 150})
				})
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	})
	if closeErr := conn.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	before, err := history(db, 1)
	if err != nil || !once || writeErr != nil {
		t.Fatalf("history: %v, released: %v, writer: %v", err, once, writeErr)
	}
	if before[0]["released_at"] != nil || len(before[0]["events"].([]Row)) != 0 {
		t.Fatalf("mixed snapshot: %#v", before)
	}
	after, err := history(db, 1)
	if err != nil || after[0].I("released_at") != 150 || len(after[0]["events"].([]Row)) != 1 {
		t.Fatalf("missing release: %#v %v", after, err)
	}
}

func TestRunFinishedIsIdempotentAndKeepsUnknownOutcome(t *testing.T) {
	db := historyTestDB(t)
	historyTestExec(t, db, "INSERT INTO leases(id,device_id,holder,acquired_at,expires_at) VALUES(1,1,'holder',1,2)")
	runID, err := runCreated(db, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := runFinished(db, runID, nil); err != nil {
		t.Fatal(err)
	}
	before, err := db.One("SELECT * FROM lease_runs WHERE id=?", runID)
	if err != nil {
		t.Fatal(err)
	}
	started, runtime := 10.0, 5.0
	if err := runFinished(db, runID, &RunOutcome{Reason: "command-exited", ExitCode: intPtr(7), RuntimeSeconds: &runtime, StartedAt: &started}); err != nil {
		t.Fatal(err)
	}
	after, err := db.One("SELECT * FROM lease_runs WHERE id=?", runID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("finalized outcome was overwritten: %#v, %v", after, err)
	}
	if after.S("reason") != "unknown" || after["exit_code"] != nil || after["runtime_seconds"] != nil || after["started_at"] != nil || !after.B("borrowed") {
		t.Fatalf("unobserved outcome was fabricated: %#v", after)
	}
	events, err := db.All("SELECT event,run_id FROM lease_events ORDER BY id")
	if err != nil || len(events) != 2 || events[0].S("event") != "run-created" || events[1].S("event") != "run-finished" || events[1].I("run_id") != runID {
		t.Fatalf("run events are not idempotent: %#v, %v", events, err)
	}
}

func TestHistoryUsesFirstOwningRunAndDoesNotInferMissingRuntime(t *testing.T) {
	db := historyTestDB(t)
	context := `{"pid":null,"pid_start":null}`
	historyTestExec(t, db, "INSERT INTO leases(id,device_id,holder,acquired_at,expires_at,released_at,context) VALUES(1,1,'holder',100,200,90,?)", context)
	historyTestExec(t, db, "INSERT INTO lease_runs(lease_id,borrowed,context,created_at,runtime_seconds) VALUES(1,1,?,1,8)", context)
	historyTestExec(t, db, "INSERT INTO lease_runs(lease_id,borrowed,context,created_at) VALUES(1,0,?,2)", context)
	historyTestExec(t, db, "INSERT INTO lease_runs(lease_id,borrowed,context,created_at,runtime_seconds,reason) VALUES(1,0,?,3,5,'command-exited')", context)
	records, err := history(db, 100)
	if err != nil {
		t.Fatal(err)
	}
	record := records[0]
	if record["runtime_seconds"] != nil || record.F("lease_seconds") != 0 {
		t.Fatalf("history inferred runtime or negative lease duration: %#v", record)
	}
	runs := record["runs"].([]Row)
	if !runs[0].B("borrowed") || runs[1].B("borrowed") || runs[1].S("reason") != "unknown" {
		t.Fatalf("history lost borrowing or unknown outcome: %#v", runs)
	}
	if record["context"].(Row).S("liveness") != "unknown" || runs[0]["context"].(Row).S("liveness") != "unknown" {
		t.Fatalf("nil PID must not imply death: %#v", record)
	}
}

func TestRunLifecycleRollsBackWhenEventCannotBeRecorded(t *testing.T) {
	db := historyTestDB(t)
	historyTestExec(t, db, "INSERT INTO leases(id,device_id,holder,acquired_at,expires_at) VALUES(1,1,'holder',1,2)")
	historyTestExec(t, db, "CREATE TRIGGER fail_event BEFORE INSERT ON lease_events BEGIN SELECT RAISE(ABORT, 'event failed'); END")
	if _, err := runCreated(db, 1, false); err == nil {
		t.Fatal("run creation must fail when its event cannot be recorded")
	}
	runs, err := db.All("SELECT * FROM lease_runs")
	if err != nil || len(runs) != 0 {
		t.Fatalf("failed creation left a partial run: %#v, %v", runs, err)
	}
	historyTestExec(t, db, "DROP TRIGGER fail_event")
	runID, err := runCreated(db, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	historyTestExec(t, db, "CREATE TRIGGER fail_event BEFORE INSERT ON lease_events BEGIN SELECT RAISE(ABORT, 'event failed'); END")
	if err := runFinished(db, runID, &RunOutcome{Reason: "command-exited", ExitCode: intPtr(0)}); err == nil {
		t.Fatal("run finalization must fail when its event cannot be recorded")
	}
	row, err := db.One("SELECT finished_at,reason FROM lease_runs WHERE id=?", runID)
	if err != nil || row["finished_at"] != nil || row["reason"] != nil {
		t.Fatalf("failed finalization left a partial outcome: %#v, %v", row, err)
	}
}

func TestEventStoresOnlyStructuredColumnsInsideCallerTransaction(t *testing.T) {
	db := historyTestDB(t)
	historyTestExec(t, db, "INSERT INTO leases(id,device_id,holder,acquired_at,expires_at) VALUES(1,1,'holder',1,2)")
	if err := db.Tx(func() error {
		return event(db, 1, "released", Row{"at": 123.0, "shutdown": false, "source": "release", "note": "PRIVATE-NOTE"})
	}); err != nil {
		t.Fatal(err)
	}
	row, err := db.One("SELECT * FROM lease_events")
	if err != nil || row.F("at") != 123 || row.B("shutdown") || row.S("source") != "release" || row["run_id"] != nil {
		t.Fatalf("wrong structured event: %#v, %v", row, err)
	}
	encoded, err := json.Marshal(row)
	if err != nil || strings.Contains(string(encoded), "PRIVATE-NOTE") {
		t.Fatalf("event stored private content: %s, %v", encoded, err)
	}
}
