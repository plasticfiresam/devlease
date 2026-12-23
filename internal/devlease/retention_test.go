package devlease

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPruneIfDueRetriesFailureAndHonorsDailyPass(t *testing.T) {
	db := historyTestDB(t)
	historyTestExec(t, db, "INSERT INTO requests(kind,name,profile,os,holder,reason,status,created_at,decided_at) VALUES('ios','old','phone','27','test','reason','rejected',1,2)")
	historyTestExec(t, db, "CREATE TRIGGER fail_delete BEFORE DELETE ON requests BEGIN SELECT RAISE(ABORT, 'busy'); END")
	if err := pruneIfDue(db); err == nil {
		t.Fatal("failed deletion must propagate")
	}
	last, err := db.One("SELECT value FROM settings WHERE key='last_prune'")
	if err != nil || last != nil {
		t.Fatalf("failed prune was marked complete: %#v, %v", last, err)
	}
	historyTestExec(t, db, "DROP TRIGGER fail_delete")
	if err := pruneIfDue(db); err != nil {
		t.Fatal(err)
	}
	last, err = db.One("SELECT value FROM settings WHERE key='last_prune'")
	if err != nil || last == nil {
		t.Fatalf("successful prune not recorded: %#v, %v", last, err)
	}
	historyTestExec(t, db, "INSERT INTO requests(kind,name,profile,os,holder,reason,status,created_at,decided_at) VALUES('ios','new','phone','27','test','reason','failed',1,2)")
	if err := pruneIfDue(db); err != nil {
		t.Fatal(err)
	}
	row, err := db.One("SELECT name FROM requests")
	if err != nil || row == nil || row.S("name") != "new" {
		t.Fatalf("automatic prune ran twice in one day: %#v, %v", row, err)
	}
}

func TestPruneIfDueDoesNotWaitForAnotherPass(t *testing.T) {
	db := historyTestDB(t)
	lock, err := os.OpenFile(filepath.Join(stateDir(), "prune.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if err := pruneIfDue(db); err != nil {
		t.Fatal(err)
	}
	last, err := db.One("SELECT value FROM settings WHERE key='last_prune'")
	if err != nil || last != nil {
		t.Fatalf("contended prune was marked complete: %#v, %v", last, err)
	}
}

func TestPruneBatchesProtectsActivityAndPreservesPublishedIDs(t *testing.T) {
	db := historyTestDB(t)
	old, recent := now()-15*86400, now()
	if err := db.Tx(func() error {
		for id := 1; id <= 205; id++ {
			if _, err := db.Exec("INSERT INTO leases(id,device_id,holder,acquired_at,expires_at,released_at) VALUES(?,1,'holder',1,2,?)", id, old); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	historyTestExec(t, db, "UPDATE leases SET released_at=NULL WHERE id=2")
	historyTestExec(t, db, "UPDATE leases SET cleanup_pending=1 WHERE id=3")
	historyTestExec(t, db, "UPDATE leases SET released_at=? WHERE id=4", recent)
	historyTestExec(t, db, "INSERT INTO lease_events(lease_id,at,event) VALUES(100,?,'cleanup-completed')", recent)
	historyTestExec(t, db, "INSERT INTO lease_runs(lease_id,borrowed,context,created_at,finished_at) VALUES(201,0,'{}',1,?)", recent)
	historyTestExec(t, db, "INSERT INTO lease_runs(lease_id,borrowed,context,created_at) VALUES(202,0,'{}',1)")
	historyTestExec(t, db, "INSERT INTO lease_runs(lease_id,borrowed,context,created_at,finished_at) VALUES(205,0,'{}',1,?)", old)
	historyTestExec(t, db, "INSERT INTO lease_events(lease_id,at,event) VALUES(205,?,'released')", old)
	preview, err := prune(db, true)
	if err != nil {
		t.Fatal(err)
	}
	if preview.I("leases") != 199 || preview.I("lease_runs") != 1 || preview.I("lease_events") != 1 || preview.I("requests") != 0 {
		t.Fatalf("incorrect preview: %#v", preview)
	}
	before, err := stats(db)
	if err != nil || before.I("leases") != 205 {
		t.Fatalf("dry run changed history: %#v, %v", before, err)
	}
	counts, err := prune(db, false)
	if err != nil || counts.I("leases") != 199 || counts.I("lease_runs") != 1 || counts.I("lease_events") != 1 {
		t.Fatalf("incorrect deletion counts: %#v, %v", counts, err)
	}
	rows, err := db.All("SELECT id FROM leases ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	want := []int{2, 3, 4, 100, 201, 202}
	if len(rows) != len(want) {
		t.Fatalf("wrong surviving leases: %#v", rows)
	}
	for i, row := range rows {
		if row.I("id") != want[i] {
			t.Fatalf("wrong surviving leases: %#v", rows)
		}
	}
	historyTestExec(t, db, "INSERT INTO leases(device_id,holder,acquired_at,expires_at) VALUES(1,'next',1,2)")
	row, err := db.One("SELECT max(id) AS id FROM leases")
	if err != nil || row.I("id") <= 205 {
		t.Fatalf("prune reused a published lease ID: %#v, %v", row, err)
	}
	violations, err := db.All("PRAGMA foreign_key_check")
	if err != nil || len(violations) != 0 {
		t.Fatalf("prune left broken references: %#v, %v", violations, err)
	}
}
