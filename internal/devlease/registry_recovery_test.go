package devlease

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

func registryRecoveryDB(t *testing.T) *DB {
	t.Helper()
	backendTestEnv(t)
	return historyTestDB(t)
}

func registryRecoveryRow(t *testing.T, db *DB, query string, args ...any) Row {
	t.Helper()
	row, err := db.One(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func registryRecoverySQLiteError(t *testing.T, err error) {
	t.Helper()
	var sqliteErr sqlite3.Error
	if !errors.As(err, &sqliteErr) || sqliteErr.Code != sqlite3.ErrConstraint {
		t.Fatalf("expected an SQLite constraint failure, got %v", err)
	}
}

func TestRegistryRecoveryMigrationRollsBackAndCanRetry(t *testing.T) {
	for _, fault := range []string{"required-value", "foreign-key", "schema-conflict"} {
		t.Run(fault, func(t *testing.T) {
			backendTestEnv(t)
			raw, err := sql.Open("sqlite3", stateFile("devlease.db"))
			if err != nil {
				t.Fatal(err)
			}
			raw.SetMaxOpenConns(1)
			t.Cleanup(func() { raw.Close() })
			legacy := &DB{DB: raw, writerTimeout: time.Second}
			oldSchema := strings.ReplaceAll(schema, " AUTOINCREMENT", "")
			oldSchema = strings.ReplaceAll(oldSchema, "holder TEXT NOT NULL", "holder TEXT")
			historyTestExec(t, legacy, oldSchema)
			historyTestExec(t, legacy, "PRAGMA user_version=1")
			historyTestExec(t, legacy, "INSERT INTO devices(id,kind,native_id,name,profile) VALUES(1,'ios','original','Original','phone')")
			historyTestExec(t, legacy, "INSERT INTO leases(id,device_id,holder,acquired_at,expires_at) VALUES(41,1,'original holder',1,2)")
			historyTestExec(t, legacy, "INSERT INTO lease_runs(id,lease_id,borrowed,context,created_at) VALUES(62,41,0,'{}',1)")
			historyTestExec(t, legacy, "INSERT INTO lease_events(id,lease_id,at,event,run_id) VALUES(73,41,1,'run-created',62)")
			var repair string
			switch fault {
			case "required-value":
				historyTestExec(t, legacy, "UPDATE leases SET holder=NULL WHERE id=41")
				repair = "UPDATE leases SET holder='repaired holder' WHERE id=41"
			case "foreign-key":
				historyTestExec(t, legacy, "UPDATE leases SET device_id=404 WHERE id=41")
				repair = "UPDATE leases SET device_id=1 WHERE id=41"
			case "schema-conflict":
				historyTestExec(t, legacy, "DROP INDEX lease_events_lease; CREATE TABLE lease_events_lease(note TEXT)")
				repair = "DROP TABLE lease_events_lease"
			}
			before := registryRecoveryRow(t, legacy, "SELECT * FROM leases WHERE id=41")
			opened, err := openDB(time.Second)
			if opened != nil {
				opened.Close()
			}
			if err == nil {
				t.Fatal("migration accepted an invalid legacy registry")
			}
			var wrapped registryError
			if !errors.As(err, &wrapped) {
				t.Fatalf("migration failure lost its registry classification: %v", err)
			}
			if got := registryRecoveryRow(t, legacy, "PRAGMA user_version").I("user_version"); got != 1 {
				t.Fatalf("failed migration advanced the schema version to %d", got)
			}
			if after := registryRecoveryRow(t, legacy, "SELECT * FROM leases WHERE id=41"); !reflect.DeepEqual(before, after) {
				t.Fatalf("failed migration changed legacy data: before=%#v, after=%#v", before, after)
			}
			definition := registryRecoveryRow(t, legacy, "SELECT sql FROM sqlite_master WHERE name='leases'")
			if strings.Contains(definition.S("sql"), "AUTOINCREMENT") {
				t.Fatal("failed migration committed a replacement table")
			}
			if row := registryRecoveryRow(t, legacy, "SELECT count(*) AS n FROM sqlite_master WHERE name GLOB 'new_*'"); row.I("n") != 0 {
				t.Fatalf("failed migration left replacement tables: %#v", row)
			}
			historyTestExec(t, legacy, repair)
			migrated, err := openDB(time.Second)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { migrated.Close() })
			if got := registryRecoveryRow(t, migrated, "PRAGMA user_version").I("user_version"); got != schemaVersion {
				t.Fatalf("retry left schema version %d", got)
			}
			if row := registryRecoveryRow(t, migrated, `SELECT l.id AS lease_id,r.id AS run_id,e.id AS event_id,e.run_id AS event_run
				FROM leases l JOIN lease_runs r ON r.lease_id=l.id JOIN lease_events e ON e.lease_id=l.id`); row.I("lease_id") != 41 || row.I("run_id") != 62 || row.I("event_id") != 73 || row.I("event_run") != 62 {
				t.Fatalf("migration retry changed published identities: %#v", row)
			}
			historyTestExec(t, migrated, "INSERT INTO leases(device_id,holder,acquired_at,expires_at) VALUES(1,'next holder',3,4)")
			if row := registryRecoveryRow(t, migrated, "SELECT max(id) AS id FROM leases"); row.I("id") <= 41 {
				t.Fatalf("migration retry reused a published ID: %#v", row)
			}
			if row := registryRecoveryRow(t, migrated, "PRAGMA foreign_key_check"); row != nil {
				t.Fatalf("migration retry left inconsistent history: %#v", row)
			}
		})
	}
}

func TestRegistryRecoveryPruneRollsBackOnlyTheInterruptedBatch(t *testing.T) {
	for _, table := range []string{"lease_events", "lease_runs", "leases"} {
		t.Run(table, func(t *testing.T) {
			db := registryRecoveryDB(t)
			historyTestExec(t, db, `WITH RECURSIVE ids(id) AS (SELECT 1 UNION ALL SELECT id+1 FROM ids WHERE id<101)
				INSERT INTO leases(id,device_id,holder,acquired_at,expires_at,released_at)
				SELECT id,1,'retained holder',1,2,3 FROM ids`)
			historyTestExec(t, db, "INSERT INTO lease_runs(lease_id,borrowed,context,created_at,finished_at,reason) SELECT id,0,'{}',1,2,'command-exited' FROM leases")
			historyTestExec(t, db, "INSERT INTO lease_events(lease_id,at,event) SELECT id,3,'released' FROM leases")
			column := "lease_id"
			if table == "leases" {
				column = "id"
			}
			historyTestExec(t, db, fmt.Sprintf("CREATE TRIGGER interrupt_prune BEFORE DELETE ON %s WHEN OLD.%s=101 BEGIN SELECT RAISE(ABORT,'interrupted prune'); END", table, column))
			_, err := prune(db, false)
			registryRecoverySQLiteError(t, err)
			// The first batch is durable; the failed batch must retain its parent
			// and both children even when earlier DELETEs in that batch succeeded.
			for _, name := range []string{"leases", "lease_runs", "lease_events"} {
				if row := registryRecoveryRow(t, db, "SELECT count(*) AS n FROM "+name); row.I("n") != 1 {
					t.Fatalf("interrupted batch lost or resurrected %s: %#v", name, row)
				}
			}
			if row := registryRecoveryRow(t, db, "SELECT holder FROM leases WHERE id=101"); row.S("holder") != "retained holder" {
				t.Fatalf("failed batch lost its lease: %#v", row)
			}
			if row := registryRecoveryRow(t, db, "SELECT reason FROM lease_runs WHERE lease_id=101"); row.S("reason") != "command-exited" {
				t.Fatalf("failed batch lost its run outcome: %#v", row)
			}
			if row := registryRecoveryRow(t, db, "SELECT event FROM lease_events WHERE lease_id=101"); row.S("event") != "released" {
				t.Fatalf("failed batch lost its event: %#v", row)
			}
			historyTestExec(t, db, "DROP TRIGGER interrupt_prune")
			counts, err := prune(db, false)
			if err != nil || counts.I("leases") != 1 || counts.I("lease_runs") != 1 || counts.I("lease_events") != 1 {
				t.Fatalf("retry did not prune exactly the remaining batch: %#v, %v", counts, err)
			}
			if row := registryRecoveryRow(t, db, "PRAGMA foreign_key_check"); row != nil {
				t.Fatalf("prune retry left orphaned history: %#v", row)
			}
		})
	}
}

func TestRegistryRecoveryPruneCompletionWriteCanBeRetried(t *testing.T) {
	db := registryRecoveryDB(t)
	historyTestExec(t, db, `INSERT INTO requests(kind,name,profile,os,holder,reason,status,created_at,decided_at)
		VALUES('ios','old request','phone','27','holder','test','rejected',1,2)`)
	historyTestExec(t, db, "CREATE TRIGGER interrupt_marker BEFORE INSERT ON settings WHEN NEW.key='last_prune' BEGIN SELECT RAISE(ABORT,'completion failed'); END")
	registryRecoverySQLiteError(t, pruneIfDue(db))
	if row := registryRecoveryRow(t, db, "SELECT value FROM settings WHERE key='last_prune'"); row != nil {
		t.Fatalf("failed completion write suppressed a retry: %#v", row)
	}
	if row := registryRecoveryRow(t, db, "SELECT count(*) AS n FROM requests"); row.I("n") != 0 {
		t.Fatalf("committed pruning was undone by marker failure: %#v", row)
	}
	historyTestExec(t, db, "DROP TRIGGER interrupt_marker")
	if err := pruneIfDue(db); err != nil {
		t.Fatal(err)
	}
	if row := registryRecoveryRow(t, db, "SELECT value FROM settings WHERE key='last_prune'"); row.F("value") <= 0 {
		t.Fatalf("retry did not record successful completion: %#v", row)
	}
}

func TestRegistryRecoveryPruneLockFailureDoesNotMarkPassComplete(t *testing.T) {
	db := registryRecoveryDB(t)
	if err := os.Mkdir(stateFile("prune.lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := pruneIfDue(db); err == nil {
		t.Fatal("unusable prune lock was ignored")
	}
	if row := registryRecoveryRow(t, db, "SELECT value FROM settings WHERE key='last_prune'"); row != nil {
		t.Fatalf("unstarted pass was marked complete: %#v", row)
	}
	if err := os.Remove(stateFile("prune.lock")); err != nil {
		t.Fatal(err)
	}
	if err := pruneIfDue(db); err != nil {
		t.Fatal(err)
	}
	if row := registryRecoveryRow(t, db, "SELECT value FROM settings WHERE key='last_prune'"); row.F("value") <= 0 {
		t.Fatalf("repaired lock did not allow a retry: %#v", row)
	}
}

func TestRegistryRecoveryPolicyErrorsDoNotProduceSuccessfulPreviews(t *testing.T) {
	db := registryRecoveryDB(t)
	historyTestExec(t, db, "INSERT INTO settings(key,value) VALUES('history_retention_days','invalid')")
	historyTestExec(t, db, "INSERT INTO leases(device_id,holder,acquired_at,expires_at,released_at) VALUES(1,'history',1,2,3)")
	if _, err := stats(db); err == nil {
		t.Fatal("stats silently substituted a default for an unreadable policy")
	}
	if _, err := prune(db, true); err == nil {
		t.Fatal("preview silently substituted a default for an unreadable policy")
	}
	if row := registryRecoveryRow(t, db, "SELECT holder FROM leases"); row.S("holder") != "history" {
		t.Fatalf("failed preview changed history: %#v", row)
	}
	historyTestExec(t, db, "UPDATE settings SET value='14' WHERE key='history_retention_days'")
	counts, err := prune(db, true)
	if err != nil || counts.I("leases") != 1 {
		t.Fatalf("repaired policy did not restore preview: %#v, %v", counts, err)
	}
	if got, err := stats(db); err != nil || got.I("leases") != 1 || got.I("history_retention_days") != 14 {
		t.Fatalf("repaired policy did not restore stats: %#v, %v", got, err)
	}
}

func TestRegistryRecoveryRunWritesCanRetryAfterSQLiteFailure(t *testing.T) {
	db := registryRecoveryDB(t)
	historyTestExec(t, db, "INSERT INTO leases(id,device_id,holder,acquired_at,expires_at) VALUES(1,1,'holder',1,2)")
	historyTestExec(t, db, "CREATE TRIGGER interrupt_run BEFORE INSERT ON lease_runs BEGIN SELECT RAISE(ABORT,'run write failed'); END")
	_, err := runCreated(db, 1, false)
	registryRecoverySQLiteError(t, err)
	if row := registryRecoveryRow(t, db, "SELECT count(*) AS n FROM lease_events"); row.I("n") != 0 {
		t.Fatalf("failed run insertion published an event: %#v", row)
	}
	historyTestExec(t, db, "DROP TRIGGER interrupt_run")
	// The insert succeeded but its journal entry did not. SQLite can reuse
	// the rolled-back ID; the caller must not finalize the next client's run.
	historyTestExec(t, db, `CREATE TRIGGER interrupt_event BEFORE INSERT ON lease_events
		WHEN NEW.event='run-created' BEGIN SELECT RAISE(ABORT,'journal failed'); END`)
	aborted, err := runCreated(db, 1, false)
	registryRecoverySQLiteError(t, err)
	historyTestExec(t, db, "DROP TRIGGER interrupt_event")
	runID, err := runCreated(db, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if aborted != 0 {
		t.Fatalf("failed creation handed ID %d to the finalizer; next run has ID %d", aborted, runID)
	}
	before := registryRecoveryRow(t, db, "SELECT * FROM lease_runs WHERE id=?", runID)
	historyTestExec(t, db, "CREATE TRIGGER interrupt_outcome BEFORE UPDATE ON lease_runs BEGIN SELECT RAISE(ABORT,'outcome write failed'); END")
	outcome := &RunOutcome{Reason: "command-exited", ExitCode: intPtr(7)}
	registryRecoverySQLiteError(t, runFinished(db, runID, outcome))
	if after := registryRecoveryRow(t, db, "SELECT * FROM lease_runs WHERE id=?", runID); !reflect.DeepEqual(before, after) {
		t.Fatalf("failed outcome write changed the run: %#v", after)
	}
	if row := registryRecoveryRow(t, db, "SELECT count(*) AS n FROM lease_events WHERE event='run-finished'"); row.I("n") != 0 {
		t.Fatalf("failed outcome write published a completion: %#v", row)
	}
	historyTestExec(t, db, "DROP TRIGGER interrupt_outcome")
	for range 2 {
		if err := runFinished(db, runID, outcome); err != nil {
			t.Fatal(err)
		}
	}
	if row := registryRecoveryRow(t, db, "SELECT finished_at,reason,exit_code FROM lease_runs WHERE id=?", runID); row["finished_at"] == nil || row.S("reason") != "command-exited" || row.I("exit_code") != 7 {
		t.Fatalf("retry lost the observed outcome: %#v", row)
	}
	if row := registryRecoveryRow(t, db, "SELECT count(*) AS n FROM lease_events WHERE event='run-finished' AND run_id=?", runID); row.I("n") != 1 {
		t.Fatalf("retry duplicated the completion event: %#v", row)
	}
	if err := runFinished(db, runID+1, outcome); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing run was reported as completed: %v", err)
	}
}

func TestRegistryRecoveryHistoryNeverReturnsPartialSnapshots(t *testing.T) {
	for _, table := range []string{"lease_runs", "lease_events"} {
		t.Run(table, func(t *testing.T) {
			db := registryRecoveryDB(t)
			historyTestExec(t, db, "INSERT INTO leases(id,device_id,holder,acquired_at,expires_at,released_at) VALUES(1,1,'holder',1,2,3)")
			historyTestExec(t, db, "INSERT INTO lease_runs(id,lease_id,borrowed,context,created_at) VALUES(1,1,0,'{}',1)")
			historyTestExec(t, db, "INSERT INTO lease_events(lease_id,at,event,run_id) VALUES(1,1,'run-created',1)")
			historyTestExec(t, db, "ALTER TABLE "+table+" RENAME TO saved_history")
			if rows, err := history(db, 10); err == nil || rows != nil {
				t.Fatalf("unreadable children produced partial history: %#v, %v", rows, err)
			}
			if table == "lease_runs" {
				if err := runFinished(db, 1, nil); err == nil {
					t.Fatal("unreadable run was reported as completed")
				}
			}
			historyTestExec(t, db, "ALTER TABLE saved_history RENAME TO "+table)
			rows, err := history(db, 10)
			if err != nil || len(rows) != 1 {
				t.Fatalf("schema repair did not restore history: %#v, %v", rows, err)
			}
			if len(rows[0]["runs"].([]Row)) != 1 || len(rows[0]["events"].([]Row)) != 1 {
				t.Fatalf("schema repair lost stored children: %#v", rows)
			}
		})
	}
}

func TestRegistryRecoveryHistoryRejectsCorruptStoredContext(t *testing.T) {
	for _, table := range []string{"leases", "lease_runs"} {
		t.Run(table, func(t *testing.T) {
			db := registryRecoveryDB(t)
			historyTestExec(t, db, "INSERT INTO leases(id,device_id,holder,acquired_at,expires_at,released_at,context) VALUES(1,1,'holder',1,2,3,'{}')")
			historyTestExec(t, db, "INSERT INTO lease_runs(id,lease_id,borrowed,context,created_at) VALUES(1,1,0,'{}',1)")
			historyTestExec(t, db, "UPDATE "+table+" SET context='not-json' WHERE id=1")
			if rows, err := history(db, 10); err == nil || rows != nil {
				t.Fatalf("corrupt context was presented as valid history: %#v, %v", rows, err)
			}
			if row := registryRecoveryRow(t, db, "SELECT context FROM "+table+" WHERE id=1"); row.S("context") != "not-json" {
				t.Fatalf("history read rewrote corrupt evidence: %#v", row)
			}
			historyTestExec(t, db, "UPDATE "+table+" SET context='{}' WHERE id=1")
			if rows, err := history(db, 10); err != nil || len(rows) != 1 || len(rows[0]["runs"].([]Row)) != 1 {
				t.Fatalf("context repair did not restore complete history: %#v, %v", rows, err)
			}
		})
	}
}

func TestRegistryRecoveryRequestFailuresPreservePendingInputAndRetry(t *testing.T) {
	for _, fault := range []string{"prune", "inventory", "devices-table", "requests-table", "home", "device-limit", "disk-limit", "insert"} {
		t.Run(fault, func(t *testing.T) {
			db := registryRecoveryDB(t)
			fixture := filepath.Join(t.TempDir(), "devices.json")
			if err := os.WriteFile(fixture, []byte(`{"devices":[]}`), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("DEVLEASE_FAKE_FILE", fixture)
			historyTestExec(t, db, `INSERT INTO settings(key,value) VALUES
				('last_prune','1e20'),('synced_ios','1e20'),('max_devices_ios','0'),('min_free_gb','0')`)
			historyTestExec(t, db, `INSERT INTO requests(kind,name,profile,os,holder,reason,status,created_at,decided_at)
				VALUES('ios','previous request','phone','27','previous holder','keep evidence','rejected',1,2)`)
			var repair func()
			switch fault {
			case "prune":
				historyTestExec(t, db, "DELETE FROM settings WHERE key='last_prune'")
				historyTestExec(t, db, "CREATE TRIGGER interrupt_request_prune BEFORE DELETE ON requests BEGIN SELECT RAISE(ABORT,'prune failed'); END")
				repair = func() { historyTestExec(t, db, "DROP TRIGGER interrupt_request_prune") }
			case "inventory":
				historyTestExec(t, db, "DELETE FROM settings WHERE key='synced_ios'")
				if err := os.WriteFile(fixture, []byte("not-json"), 0o600); err != nil {
					t.Fatal(err)
				}
				repair = func() {
					if err := os.WriteFile(fixture, []byte(`{"devices":[]}`), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			case "devices-table", "requests-table":
				table := strings.TrimSuffix(fault, "-table")
				historyTestExec(t, db, "ALTER TABLE "+table+" RENAME TO saved_request_table")
				repair = func() { historyTestExec(t, db, "ALTER TABLE saved_request_table RENAME TO "+table) }
			case "home":
				home := homeDir()
				t.Setenv("HOME", filepath.Join(t.TempDir(), "missing-home"))
				repair = func() { t.Setenv("HOME", home) }
			case "device-limit", "disk-limit":
				key := "max_devices_ios"
				if fault == "disk-limit" {
					key = "min_free_gb"
				}
				historyTestExec(t, db, "UPDATE settings SET value='invalid' WHERE key=?", key)
				repair = func() { historyTestExec(t, db, "UPDATE settings SET value='0' WHERE key=?", key) }
			case "insert":
				historyTestExec(t, db, "CREATE TRIGGER interrupt_request BEFORE INSERT ON requests BEGIN SELECT RAISE(ABORT,'request write failed'); END")
				repair = func() { historyTestExec(t, db, "DROP TRIGGER interrupt_request") }
			}
			req := DeviceRequest{Kind: "ios", Name: "Recovery phone", Profile: "new-model", OS: "27", Reason: "preserve this reason"}
			if out, err := requestDevice(db, req); err == nil || out != nil {
				t.Fatalf("failed request was reported as accepted: %#v, %v", out, err)
			}
			requestTable := "requests"
			if fault == "requests-table" {
				requestTable = "saved_request_table"
			}
			if row := registryRecoveryRow(t, db, "SELECT name,reason FROM "+requestTable); row.S("name") != "previous request" || row.S("reason") != "keep evidence" {
				t.Fatalf("failed request changed existing evidence: %#v", row)
			}
			if row := registryRecoveryRow(t, db, "SELECT count(*) AS n FROM "+requestTable); row.I("n") != 1 {
				t.Fatalf("failed request left a partial row: %#v", row)
			}
			repair()
			out, err := requestDevice(db, req)
			if err != nil || out.S("status") != "pending" || out.I("request") == 0 {
				t.Fatalf("repaired request could not be retried: %#v, %v", out, err)
			}
			again, err := requestDevice(db, req)
			if err != nil || again.I("request") != out.I("request") {
				t.Fatalf("retry duplicated the pending request: %#v, %v", again, err)
			}
			if row := registryRecoveryRow(t, db, "SELECT count(*) AS n,min(reason) AS reason FROM requests WHERE name=?", req.Name); row.I("n") != 1 || row.S("reason") != req.Reason {
				t.Fatalf("retry lost or duplicated immutable request input: %#v", row)
			}
		})
	}
}

func TestRegistryRecoveryRegistrationDiagnosticFailureKeepsNativeIdentity(t *testing.T) {
	db := registryRecoveryDB(t)
	fixture := filepath.Join(t.TempDir(), "devices.json")
	if err := os.WriteFile(fixture, []byte(`{"devices":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVLEASE_FAKE_FILE", fixture)
	historyTestExec(t, db, `INSERT INTO requests(id,kind,name,profile,os,holder,reason,status,created_at)
		VALUES(1,'ios','Recovery phone','phone','27','holder','test','pending',1)`)
	historyTestExec(t, db, "CREATE TRIGGER interrupt_registration BEFORE INSERT ON devices BEGIN SELECT RAISE(ABORT,'registration failed'); END")
	historyTestExec(t, db, "CREATE TRIGGER interrupt_diagnostic BEFORE UPDATE OF result ON requests WHEN NEW.result LIKE 'registration pending:%' BEGIN SELECT RAISE(ABORT,'diagnostic failed'); END")
	out, err := decide(db, 1, true)
	registryRecoverySQLiteError(t, err)
	if out != nil {
		t.Fatalf("failed registration diagnostic reported success: %#v", out)
	}
	if row := registryRecoveryRow(t, db, "SELECT status,created_native_id,result FROM requests WHERE id=1"); row.S("status") != "approved" || row.S("created_native_id") != "Recovery phone" || row.S("result") != "registration pending" {
		t.Fatalf("diagnostic failure lost the created SDK identity: %#v", row)
	}
	if row := registryRecoveryRow(t, db, "SELECT count(*) AS n FROM devices WHERE native_id='Recovery phone'"); row.I("n") != 0 {
		t.Fatalf("failed registration partially committed inventory: %#v", row)
	}
	historyTestExec(t, db, "DROP TRIGGER interrupt_registration; DROP TRIGGER interrupt_diagnostic")
	for range 2 {
		out, err = decide(db, 1, true)
		if err != nil || out.S("status") != "created" {
			t.Fatalf("registration retry failed: %#v, %v", out, err)
		}
	}
	log, err := os.ReadFile(backendFakeLogPath(fixture))
	if err != nil || string(log) != "create Recovery phone\n" {
		t.Fatalf("retry repeated SDK creation: %q, %v", log, err)
	}
	if row := registryRecoveryRow(t, db, "SELECT count(*) AS n FROM devices WHERE native_id='Recovery phone' AND present=1"); row.I("n") != 1 {
		t.Fatalf("retry did not register exactly the existing SDK device: %#v", row)
	}
}
