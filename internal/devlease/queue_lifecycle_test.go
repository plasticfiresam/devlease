package devlease

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/mattn/go-sqlite3"
)

func TestEarlierCompatibleWaiterKeepsPriority(t *testing.T) {
	db, m, _, _ := idleTestDB(t, false)
	idleScan(t, m, db, "ios")
	historyTestExec(t, db, `INSERT INTO devices(kind,native_id,name,profile,os) VALUES('ios','ALT','Second phone','phone','18')`)
	historyTestExec(t, db, `INSERT INTO waiters(kind,profile,os,device,holder,pid,since) VALUES('ios','pHoNe','18','PHONE','first',?,?)`, os.Getpid(), now())
	req := reservation{selector: selector{kind: "ios", profile: "phone"}, ttl: 60}
	lease, err := acquire(t.Context(), db, req)
	if err != nil || lease.NativeID != "ALT" {
		t.Fatalf("jumped the earlier ticket or blocked an unrelated device: %+v, %v", lease, err)
	}
	req.device = "PHONE"
	_, err = acquire(t.Context(), db, req)
	var status exitError
	if !errors.As(err, &status) || status.code != 75 {
		t.Fatalf("expected queue timeout, got %v", err)
	}
	waiters, err := db.All("SELECT holder FROM waiters")
	if err != nil || len(waiters) != 1 || waiters[0].S("holder") != "first" {
		t.Fatalf("timed-out caller damaged the queue: %v, %v", waiters, err)
	}
}

func TestCancellationDuringWriterContentionCannotGrant(t *testing.T) {
	db, m, _, _ := idleTestDB(t, false)
	idleScan(t, m, db, "ios")
	writer, err := openDB(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err := writer.begin("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}

	// Cancel exactly as SQLite prepares the retry, then let that retry take
	// the writer lock. No wall-clock delay or scheduler ordering is required.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	attempts := 0
	var unlockErr error
	err = conn.Raw(func(driver any) error {
		driver.(*sqlite3.SQLiteConn).RegisterAuthorizer(func(action int, op, _, _ string) int {
			if action == sqlite3.SQLITE_TRANSACTION && op == "BEGIN" {
				attempts++
				if attempts == 2 {
					cancel()
					_, unlockErr = writer.Exec("ROLLBACK")
				}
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
	req := ticket{reservation: reservation{selector: selector{kind: "ios"}, ttl: 60}, started: time.Now()}
	lease, err := req.await(ctx, db, time.Now().Add(time.Second))
	if unlockErr != nil || !errors.Is(err, context.Canceled) || lease != nil {
		t.Fatalf("cancelled request: lease=%v error=%v unlock=%v", lease, err, unlockErr)
	}
	row, err := db.One(`SELECT (SELECT COUNT(*) FROM leases)+(SELECT COUNT(*) FROM waiters)+
		(SELECT COUNT(*) FROM lease_events) AS writes`)
	if err != nil || row.I("writes") != 0 {
		t.Fatalf("cancelled request published state: %v, %v", row, err)
	}
}

func TestGrantRollsBackAtEveryPublicationBoundary(t *testing.T) {
	for _, tc := range []struct{ name, operation string }{
		{"enqueue", "INSERT ON waiters"},
		{"reserve", "INSERT ON leases"},
		{"journal", "INSERT ON lease_events"},
		{"generation", "INSERT ON settings WHEN NEW.key LIKE 'last_lease_%'"},
		{"dequeue", "DELETE ON waiters"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, m, _, _ := idleTestDB(t, false)
			idleScan(t, m, db, "ios")
			historyTestExec(t, db, "CREATE TRIGGER reject_write BEFORE "+tc.operation+" BEGIN SELECT RAISE(ABORT,'write refused'); END")
			req := reservation{selector: selector{kind: "ios"}, ttl: 60}
			lease, err := acquire(t.Context(), db, req)
			if lease != nil || err == nil || !strings.Contains(err.Error(), "write refused") {
				t.Fatalf("failed grant: %+v, %v", lease, err)
			}
			row, err := db.One(`SELECT (SELECT COUNT(*) FROM leases)+(SELECT COUNT(*) FROM lease_events)+
				(SELECT COUNT(*) FROM waiters)+(SELECT COUNT(*) FROM settings WHERE key LIKE 'last_lease_%') AS leaked`)
			if err != nil || row.I("leaked") != 0 {
				t.Fatalf("partial grant survived rollback: %v, %v", row, err)
			}
			historyTestExec(t, db, "DROP TRIGGER reject_write")
			lease, err = acquire(t.Context(), db, req)
			if err != nil || lease.NativeID != "PHONE" {
				t.Fatalf("retry: %+v, %v", lease, err)
			}
		})
	}
}

func TestCleanupFailureKeepsReservationUntilRetry(t *testing.T) {
	db, _, _, _ := idleTestDB(t, false)
	req := reservation{selector: selector{kind: "ios"}, ttl: 60}
	lease, err := acquire(t.Context(), db, req)
	if err != nil {
		t.Fatal(err)
	}
	historyTestExec(t, db, `CREATE TRIGGER no_cleanup BEFORE UPDATE ON leases WHEN OLD.cleanup_pending=1 AND NEW.cleanup_pending=0 BEGIN SELECT RAISE(ABORT,'cleanup not persisted'); END`)
	if _, err := release(db, lease.ID, true, "release"); err == nil || !strings.Contains(err.Error(), "cleanup not persisted") {
		t.Fatalf("reported success despite lost cleanup: %v", err)
	}
	if _, err := release(db, lease.ID, false, "release"); !isBad(err) {
		t.Fatalf("changed shutdown after it started: %v", err)
	}
	if next, err := acquire(t.Context(), db, req); err == nil || next != nil {
		t.Fatalf("reassigned during pending cleanup: %+v, %v", next, err)
	}
	historyTestExec(t, db, "DROP TRIGGER no_cleanup")
	ended, err := release(db, lease.ID, true, "release")
	if err != nil || ended.CleanupPending || ended.EndReason == nil || *ended.EndReason != "released" {
		t.Fatalf("retry failed: %+v, %v", ended, err)
	}
}

func TestFailedExpiryAndReleaseDoNotPartiallyEndLeases(t *testing.T) {
	for _, cause := range []string{"expired", "released"} {
		t.Run(cause, func(t *testing.T) {
			db, _, _, _ := idleTestDB(t, false)
			lease, err := acquire(t.Context(), db, reservation{selector: selector{kind: "ios"}, ttl: 60})
			if err != nil {
				t.Fatal(err)
			}
			historyTestExec(t, db, `CREATE TRIGGER busy_lease BEFORE UPDATE OF released_at ON leases BEGIN SELECT RAISE(ABORT,'registry full'); END`)
			if cause == "expired" {
				historyTestExec(t, db, "UPDATE leases SET expires_at=1")
				err = maintain(db, "status")
			} else {
				_, err = release(db, lease.ID, true, "release")
			}
			if err == nil || !strings.Contains(err.Error(), "registry full") {
				t.Fatalf("lost registry failure: %v", err)
			}
			current, err := leaseView(db, lease.ID, nil)
			if err != nil || current.ReleasedAt != nil || current.CleanupPending {
				t.Fatalf("partial termination: %+v, %v", current, err)
			}
			historyTestExec(t, db, "DROP TRIGGER busy_lease")
			if cause == "expired" {
				if err := maintain(db, "status"); err != nil {
					t.Fatal(err)
				}
			} else if _, err := release(db, lease.ID, true, "release"); err != nil {
				t.Fatal(err)
			}
			current, err = leaseView(db, lease.ID, nil)
			if err != nil || current.EndReason == nil || *current.EndReason != cause || current.CleanupPending {
				t.Fatalf("retry: %+v, %v", current, err)
			}
		})
	}
}

func TestCleanupSkipsOutOfScopeAndSupersededReservations(t *testing.T) {
	db, m, _, _ := idleTestDB(t, false)
	idleScan(t, m, db, "ios")
	id, err := exactDevice(db, "ios", "PHONE")
	if err != nil {
		t.Fatal(err)
	}
	addIdleTestLease(t, db, id, true, true)
	deadline := time.Now().Add(time.Second)
	for _, tc := range []struct {
		filter   *selector
		deadline time.Time
	}{
		{&selector{kind: "android"}, deadline}, {nil, time.Time{}},
	} {
		progress, err := cleanDue(db, "acquire", 0, tc.filter, nil, tc.deadline)
		if err != nil || progress.attempted {
			t.Fatalf("unexpected cleanup: %+v, %v", progress, err)
		}
	}
	// A second client completed the old cleanup and granted the device
	// between selecting candidates and locking the target.
	row, err := db.One("SELECT id FROM leases WHERE device_id=?", id)
	if err != nil {
		t.Fatal(err)
	}
	historyTestExec(t, db, "UPDATE leases SET cleanup_pending=0")
	addIdleTestLease(t, db, id, false, false)
	lock, err := lockDevice(id, 0)
	if err != nil || lock == nil {
		t.Fatalf("device lock: %v", err)
	}
	defer closeOwnedFile(lock)
	target := cleanupTarget{leaseID: row.I("id"), device: Device{ID: id, Kind: "ios", NativeID: "PHONE"}}
	done, err := cleanLocked(db, target, lock, deadline, true, "web")
	if err != nil || done {
		t.Fatalf("old cleanup applied to a new lease: %v, %v", done, err)
	}
	if _, err := os.Stat(backendFakeLogPath(os.Getenv("DEVLEASE_FAKE_FILE"))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected SDK action: %v", err)
	}
}

func TestRegistryWatchFailureFallsBackToCancellableWait(t *testing.T) {
	for _, reason := range []string{"overflow", "closed errors", "closed events"} {
		t.Run(reason, func(t *testing.T) {
			watcher, err := fsnotify.NewWatcher()
			if err != nil {
				t.Fatal(err)
			}
			events := make(chan fsnotify.Event)
			failures := make(chan error, 1)
			switch reason {
			case "overflow":
				failures <- fsnotify.ErrEventOverflow
			case "closed errors":
				close(failures)
			case "closed events":
				close(events)
			}
			watch := registryWatch{watcher: watcher, events: events, errors: failures}
			defer watch.close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if err := watch.untilChange(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if watch.events != nil || watch.errors != nil {
				t.Fatal("dead subscription would leave the waiter spinning")
			}
			cancel()
			if err := watch.untilChange(ctx, nil); !errors.Is(err, context.Canceled) {
				t.Fatalf("lost cancellation: %v", err)
			}
		})
	}
}

func TestBrokenDeviceLockBlocksAcquisitionAndCleanup(t *testing.T) {
	db, m, _, _ := idleTestDB(t, false)
	idleScan(t, m, db, "ios")
	lock := filepath.Join(stateDir(), "device-1.lock")
	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}
	req := reservation{selector: selector{kind: "ios"}, ttl: 60}
	if lease, err := acquire(t.Context(), db, req); lease != nil || err == nil || !strings.Contains(err.Error(), "device-1.lock") {
		t.Fatalf("grant with broken lock: %v, %v", lease, err)
	}
	addIdleTestLease(t, db, 1, true, true)
	if err := maintain(db, "serve"); err == nil || !strings.Contains(err.Error(), "device-1.lock") {
		t.Fatalf("silently skipped cleanup: %v", err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	req.wait = 1
	lease, err := acquire(t.Context(), db, req)
	if err != nil || lease.NativeID != "PHONE" {
		t.Fatalf("recovery after repairing lock: %+v, %v", lease, err)
	}
}
