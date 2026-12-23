package devlease

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

func alive(pid int, start string, timeout time.Duration) string {
	if pid <= 0 {
		return "unknown"
	}
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return "dead"
	} else if err != nil || start == "" {
		return "unknown"
	}
	return processIdentityStatus(pid, start, timeout)
}

// Collect proof before the write lock. The predicate under the lock binds
// observations to the exact holder and rechecks TTL (a renewal may race us).
type liveness struct{ deadLeases, deadWaiters []Row }

func observe(db *DB, budget time.Duration) (liveness, error) {
	var seen liveness
	deadline := time.Now().Add(budget)
	rows, err := db.All("SELECT id,pid,pid_start FROM leases WHERE released_at IS NULL AND expires_at>? AND pid IS NOT NULL", now())
	if err != nil {
		return seen, err
	}
	for _, r := range rows {
		remain := time.Until(deadline)
		if remain <= 0 {
			break
		}
		if alive(r.I("pid"), r.S("pid_start"), min(remain, 200*time.Millisecond)) == "dead" {
			seen.deadLeases = append(seen.deadLeases, r)
		}
	}
	rows, err = db.All("SELECT id,pid FROM waiters")
	if err != nil {
		return seen, err
	}
	for _, r := range rows {
		if alive(r.I("pid"), "", 0) == "dead" {
			seen.deadWaiters = append(seen.deadWaiters, r)
		}
	}
	return seen, nil
}

func (seen liveness) apply(db *DB) error {
	at := now()
	end := func(id int, why string) error {
		if _, err := db.Exec("UPDATE leases SET released_at=?,end_reason=?,cleanup_pending=1 WHERE id=?", at, why, id); err != nil {
			return err
		}
		return event(db, id, why, Row{"at": at})
	}
	expired, err := db.All("SELECT id FROM leases WHERE released_at IS NULL AND expires_at<=?", at)
	if err != nil {
		return err
	}
	for _, r := range expired {
		if err = end(r.I("id"), "expired"); err != nil {
			return err
		}
	}
	for _, r := range seen.deadLeases {
		active, err := db.One("SELECT id FROM leases WHERE id=? AND released_at IS NULL AND pid=? AND pid_start IS ?", r["id"], r["pid"], r["pid_start"])
		if err != nil {
			return err
		}
		if active != nil {
			if err = end(r.I("id"), "holder-dead"); err != nil {
				return err
			}
		}
	}
	for _, r := range seen.deadWaiters {
		if _, err = db.Exec("DELETE FROM waiters WHERE id=? AND pid=?", r["id"], r["pid"]); err != nil {
			return err
		}
	}
	return nil
}

func withReap(db *DB, budget time.Duration, fn func() error) error {
	seen, err := observe(db, budget)
	if err != nil {
		return err
	}
	return db.Tx(func() error {
		if err := seen.apply(db); err != nil {
			return err
		}
		if fn != nil {
			return fn()
		}
		return nil
	})
}
func reap(db *DB, budget time.Duration) error { return withReap(db, budget, nil) }

func maintain(db *DB, source string) error {
	active, err := db.One(`SELECT 1 FROM leases WHERE released_at IS NULL UNION ALL SELECT 1 FROM waiters LIMIT 1`)
	if err != nil {
		return err
	}
	if active != nil {
		if err = reap(db, time.Second); err != nil {
			return err
		}
	}
	if _, err = cleanDue(db, source, 0, nil, nil, time.Now().Add(30*time.Second)); err != nil {
		return err
	}
	return pruneIfDue(db)
}

func renew(db *DB, id int, ttl float64) (*Lease, error) {
	if err := checkTTL(db, ttl); err != nil {
		return nil, err
	}
	active := false
	err := withReap(db, time.Second, func() error {
		at := now()
		result, err := db.Exec("UPDATE leases SET expires_at=? WHERE id=? AND released_at IS NULL", at+ttl, id)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		active = true
		return event(db, id, "renewed", Row{"at": at})
	})
	if err != nil {
		return nil, err
	}
	if !active {
		return nil, bad("lease %d is not active (expired or released)", id)
	}
	return leaseView(db, id, loadSerialOverrides())
}

// release ends a lease exactly once. A repeated release may retry pending
// cleanup but cannot cancel the original shutdown decision.
func release(db *DB, id int, shutdown bool, source string) (*Lease, error) {
	err := db.Tx(func() error {
		r, err := db.One("SELECT device_id,released_at,cleanup_pending FROM leases WHERE id=?", id)
		if err != nil {
			return err
		}
		if r == nil {
			return bad("no lease %d", id)
		}
		if r["released_at"] != nil {
			if !shutdown && r.B("cleanup_pending") {
				return bad("cleanup already started; --keep-booted cannot cancel it")
			}
			return nil
		}
		pending := shutdown
		if !shutdown {
			groups, err := ownedGroups(r.I("device_id"))
			if err != nil {
				return err
			}
			pending = len(groups) > 0
		}
		at := now()
		_, err = db.Exec("UPDATE leases SET released_at=?,end_reason='released',cleanup_pending=?,cleanup_shutdown=? WHERE id=?", at, pending, shutdown, id)
		if err != nil {
			return err
		}
		return event(db, id, "released", Row{"at": at, "shutdown": shutdown})
	})
	if err != nil {
		return nil, err
	}
	if _, err = cleanDue(db, source, id, nil, nil, time.Now().Add(30*time.Second)); err != nil {
		return nil, err
	}
	return leaseView(db, id, loadSerialOverrides())
}

// cleanupTarget captures the device and port that were eligible before lock
// acquisition. A later assignment must never inherit an old shutdown request.
type cleanupTarget struct {
	leaseID int
	device  Device
}

type cleanupProgress struct {
	attempted, contended bool
}

// Retry at most once per operation. An explicit release is the only way to
// bypass the shared backoff. A contended device lock does not count as a try.
func cleanDue(db *DB, source string, only int, spec *selector, tried map[int]bool, deadline time.Time) (cleanupProgress, error) {
	var progress cleanupProgress
	force := source == "release" || source == "web"
	candidates, err := db.All(`SELECT l.id AS lease_id,d.id,d.kind,d.native_id,d.name,d.profile,d.os,d.port
		FROM leases l JOIN devices d ON d.id=l.device_id
		WHERE l.cleanup_pending=1 AND (? OR l.cleanup_retry_at<=?) AND (?=0 OR l.id=?)
		ORDER BY l.id`, force, now(), only, only)
	if err != nil {
		return progress, err
	}
	for _, row := range candidates {
		id := row.I("lease_id")
		d := deviceFromRow(row)
		if tried[id] || spec != nil && !spec.matches(d) {
			continue
		}
		if time.Until(deadline) <= 0 {
			break
		}
		lock, err := lockDevice(d.ID, 0)
		if err != nil {
			return progress, err
		}
		if lock == nil {
			progress.contended = true
			continue
		}
		done, err := cleanLocked(db, cleanupTarget{id, d}, lock, deadline, force, source)
		lock.Close()
		if err != nil {
			return progress, err
		}
		if done {
			progress.attempted = true
			if tried != nil {
				tried[id] = true
			}
		}
	}
	return progress, nil
}

// cleanLocked revalidates the target after acquiring its lock. Keep that lock
// (but never the database writer) while stopping processes and the SDK device.
func cleanLocked(db *DB, target cleanupTarget, lock *os.File, deadline time.Time, force bool, source string) (bool, error) {
	id, d := target.leaseID, target.device
	var shutdown bool
	var previousFailures int
	// Synchronize with any writer that already checked the device lock but
	// has not yet committed its assignment. A read snapshot can miss it.
	err := db.Tx(func() error {
		return db.QueryRow(`SELECT l.cleanup_shutdown,l.cleanup_failures
		FROM leases l JOIN devices d ON d.id=l.device_id
		WHERE l.id=? AND l.device_id=? AND d.kind=? AND d.native_id=? AND COALESCE(d.port,0)=?
		AND l.cleanup_pending=1 AND l.released_at IS NOT NULL AND (? OR l.cleanup_retry_at<=?)
		AND NOT EXISTS(SELECT 1 FROM leases WHERE device_id=l.device_id AND released_at IS NULL)`,
			id, d.ID, d.Kind, d.NativeID, d.Port, force, now()).Scan(&shutdown, &previousFailures)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	failure := stopOwned(d.ID, deadline)
	if failure == nil && shutdown {
		failure = shutdownDevice(d, []*os.File{lock}, deadline)
	}
	at := now()
	failures, retry, why := 0, 0.0, "cleanup-completed"
	var message any
	if failure != nil {
		failures = previousFailures + 1
		retry = at + float64(min(300, 5<<min(failures-1, 6)))
		why = "cleanup-failed"
		message = failure.Error()
		fmt.Fprintf(os.Stderr, "devlease: CLEANUP_PENDING: lease %d, %s: %v. Fix the backend, then retry devlease release %d; verify with devlease status --json\n", id, d.NativeID, failure, id)
	}
	err = db.Tx(func() error {
		_, err := db.Exec(`UPDATE leases SET cleanup_pending=?,cleanup_error=?,cleanup_failures=?,cleanup_retry_at=? WHERE id=? AND cleanup_pending=1`, failure != nil, message, failures, retry, id)
		if err != nil {
			return err
		}
		return event(db, id, why, Row{"at": at, "source": source})
	})
	return true, err
}
