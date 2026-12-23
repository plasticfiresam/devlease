package devlease

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
)

type selector struct{ kind, profile, version, device string }

func osMatches(actual, requested string) bool {
	return requested == "" || actual == requested || strings.HasPrefix(actual, requested+".")
}

func (s selector) matches(d Device) bool {
	if s.kind != d.Kind || !osMatches(d.OS, s.version) {
		return false
	}
	if s.device != "" && s.device != d.Name && s.device != d.NativeID {
		return false
	}
	switch s.profile {
	case "":
		return true
	case "phone", "tablet":
		return d.Profile == s.profile
	default:
		return strings.Contains(strings.ToLower(d.Name), strings.ToLower(s.profile))
	}
}

func holder() string {
	if h := os.Getenv("DEVLEASE_HOLDER"); h != "" {
		return h
	}
	dir, _ := os.Getwd()
	return dir
}

func checkTTL(db *DB, ttl float64) error {
	cap, err := db.Cfg("max_ttl")
	if err != nil {
		return err
	}
	if ttl <= 0 || math.IsNaN(ttl) || ttl > float64(cap) {
		return bad("--ttl must be between 1s and %ds (the machine-wide cap), got %gs", cap, ttl)
	}
	return nil
}

func optional(s string) any {
	if s == "" {
		return nil
	}
	return s
}

type reservation struct {
	selector
	pid            int
	run, boot      bool
	ttl, wait      float64
	waitText, note string
}
type ticket struct {
	reservation
	overrides                 serialOverrides
	id                        int
	holder, launch, hookOwner string
	birth                     any
	started                   time.Time
	contended                 bool
}

// attempt enqueues and selects under the same writer reservation. Older
// waiters only take priority for devices that also match their selectors.
func (t *ticket) attempt(ctx context.Context, db *DB) (*Lease, error) {
	t.contended = false
	var lease *Lease
	err := withReap(db, time.Second, func() error {
		// BEGIN IMMEDIATE may have waited behind another writer. Don't
		// acquire and then shut down a device on behalf of a cancelled client.
		if err := ctx.Err(); err != nil {
			return err
		}
		devices, err := db.All(`SELECT *,EXISTS(SELECT 1 FROM leases WHERE device_id=devices.id AND `+busyLease+`) AS busy FROM devices WHERE kind=? AND present=1 ORDER BY name`, t.kind)
		if err != nil {
			return err
		}
		found, busy := false, 0
		for _, d := range devices {
			if t.matches(deviceFromRow(d)) {
				found = true
			}
			if d.B("busy") {
				busy++
			}
		}
		if !found {
			return exitError{3, fmt.Sprintf("no %s device in the pool matches profile=%q os=%q device=%q. If you need it, ask: devlease request-device --kind %s ...", t.kind, t.profile, t.version, t.device, t.kind)}
		}
		if t.id == 0 {
			result, err := db.Exec(`INSERT INTO waiters(kind,profile,os,device,holder,pid,note,since) VALUES(?,?,?,?,?,?,?,?)`, t.kind, optional(t.profile), optional(t.version), optional(t.device), t.holder, os.Getpid(), t.note, now())
			if err != nil {
				return err
			}
			n, err := result.LastInsertId()
			if err != nil {
				return err
			}
			t.id = int(n)
		}
		limit, err := db.Cfg("limit_" + t.kind)
		if err != nil || busy >= limit {
			return err
		}
		lease, err = t.assign(db, devices)
		if err != nil {
			return err
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	return lease, nil
}

func (t *ticket) assign(db *DB, devices []Row) (*Lease, error) {
	earlier, err := db.All("SELECT profile,os,device FROM waiters WHERE kind=? AND id<? ORDER BY id", t.kind, t.id)
	if err != nil {
		return nil, err
	}
candidates:
	for _, row := range devices {
		d := deviceFromRow(row)
		if row.B("busy") || !t.matches(d) {
			continue
		}
		for _, w := range earlier {
			other := selector{t.kind, w.S("profile"), w.S("os"), w.S("device")}
			if other.matches(d) {
				continue candidates
			}
		}
		lock, err := lockDevice(d.ID, 0)
		if err != nil {
			return nil, err
		}
		if lock == nil {
			t.contended = true
			continue
		}
		owned, err := ownedBusy(d.ID)
		_ = lock.Close()
		if err != nil {
			return nil, err
		}
		if !owned {
			return t.grant(db, d)
		}
	}
	return nil, nil
}

func (t *ticket) grant(db *DB, d Device) (*Lease, error) {
	var pid, port any
	if t.pid > 0 {
		pid = t.pid
	}
	if d.Port != 0 {
		port = d.Port
	}
	at := now()
	result, err := db.Exec(`INSERT INTO leases(device_id,lease_port,holder,pid,note,acquired_at,
		expires_at,pid_start,run_owner,wait_seconds,context,hook_owner) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		d.ID, port, t.holder, pid, t.note, at, at+t.ttl, t.birth, t.run, time.Since(t.started).Seconds(), t.launch, t.hookOwner)
	if err != nil {
		return nil, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return nil, err
	}
	if err = event(db, int(id), "acquired", Row{"at": at}); err != nil {
		return nil, err
	}
	// A browser may miss an entire lease. Keep the generation even after
	// history pruning, in the same commit that makes the lease visible.
	if _, err = db.Exec("INSERT OR REPLACE INTO settings(key,value) VALUES(?,?)", fmt.Sprintf("last_lease_%d", d.ID), id); err != nil {
		return nil, err
	}
	if _, err = db.Exec("DELETE FROM waiters WHERE id=?", t.id); err != nil {
		return nil, err
	}
	return leaseView(db, int(id), t.overrides)
}

func (t *ticket) waiting(db *DB) error {
	rows, err := db.All(`SELECT l.holder,l.note,l.expires_at,d.name FROM leases l JOIN devices d ON d.id=l.device_id WHERE l.released_at IS NULL AND d.kind=? ORDER BY l.expires_at`, t.kind)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "devlease: no free %s device for profile=%q os=%q device=%q, waiting\n", t.kind, t.profile, t.version, t.device)
	for _, r := range rows {
		fmt.Fprintf(os.Stderr, "devlease:   %s: held by %s for another %ds: %s\n", r.S("name"), r.S("holder"), max(0, int(r.F("expires_at")-now())), r.S("note"))
	}
	return nil
}

// A waiter keeps its SQLite connection open, so the WAL remains linked.
// Watching the WAL also picks up changes made by older clients. Subscribe
// before re-checking availability to close the lost-wakeup window.
type registryWatch struct {
	watcher *fsnotify.Watcher
	events  <-chan fsnotify.Event
	errors  <-chan error
}

func watchRegistry() registryWatch {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return registryWatch{}
	}
	dir, err := registryDirectory()
	if err != nil || w.Add(filepath.Join(dir, "devlease.db-wal")) != nil {
		_ = w.Close()
		return registryWatch{}
	}
	return registryWatch{w, w.Events, w.Errors}
}

func (w *registryWatch) close() {
	if w.watcher != nil {
		_ = w.watcher.Close()
		*w = registryWatch{}
	}
}

// wait normally relies on WAL events. Process exits can release a file lock
// or invalidate a PID-bound lease without writing to the registry.
func (w *registryWatch) wait(ctx context.Context, db *DB, deadline time.Time, contended bool) error {
	limit := min(time.Until(deadline), time.Second)
	if contended {
		limit = min(limit, 50*time.Millisecond)
	}
	r, err := db.One(`SELECT MIN(due) AS due, MAX(tracks_pid) AS tracks_pid FROM (
		SELECT MIN(expires_at) AS due, MAX(pid IS NOT NULL) AS tracks_pid FROM leases WHERE released_at IS NULL
		UNION ALL SELECT MIN(cleanup_retry_at), 0 FROM leases WHERE cleanup_pending=1 AND cleanup_retry_at>?)`, now())
	if err != nil {
		return err
	}
	// A PID may die without a WAL write. Keep the one-second safety net
	// for long waits, but leave time for cleanup before a short deadline.
	if r.B("tracks_pid") && time.Until(deadline) < 2*time.Second {
		limit = min(limit, 100*time.Millisecond)
	}
	if r["due"] != nil {
		limit = min(limit, seconds(r.F("due")-now()))
	}
	timer := time.NewTimer(limit)
	defer timer.Stop()
	return w.untilChange(ctx, timer.C)
}

func (w *registryWatch) untilChange(ctx context.Context, timeout <-chan time.Time) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timeout:
	case _, ok := <-w.events:
		if !ok {
			w.close()
		}
	case err, ok := <-w.errors:
		// A lost event or closed watcher invalidates the subscription.
		// Recheck immediately, then rely on the bounded fallback.
		if !ok || err != nil {
			w.close()
		}
	}
	return nil
}

// acquire owns the waiter until a committed grant removes it. Wait outside
// transactions, subscribe before retrying and never hand a caller an
// unverified Android assignment when boot was not requested.
func acquire(ctx context.Context, db *DB, req reservation) (lease *Lease, err error) {
	if err = pruneIfDue(db); err != nil {
		return nil, err
	}
	if err = syncDevices(ctx, db, req.kind, false); err != nil {
		return nil, err
	}
	owner, err := json.Marshal(captureHookOwner(req.pid))
	if err != nil {
		return nil, err
	}
	launch := launchContext()
	data, err := json.Marshal(launch)
	if err != nil {
		return nil, err
	}
	t := ticket{
		reservation: req, holder: holder(), launch: string(data), hookOwner: string(owner),
		overrides: loadSerialOverrides(), started: time.Now(),
	}
	if req.pid == os.Getpid() {
		t.birth = launch["pid_start"]
	} else if req.pid > 0 {
		_, start, _, ok := processInfo(req.pid, 200*time.Millisecond)
		if ok {
			t.birth = start
		}
	}
	deadline := t.started.Add(seconds(t.wait))
	defer func() {
		if t.id != 0 {
			removeErr := db.Tx(func() error { _, e := db.Exec("DELETE FROM waiters WHERE id=? AND pid=?", t.id, os.Getpid()); return e })
			if err == nil {
				err = removeErr
			}
		}
	}()
	lease, err = t.await(ctx, db, deadline)
	if err != nil {
		return nil, err
	}
	t.id = 0
	if t.kind == "android" && !t.boot {
		if err = verifyLease(ctx, db, lease.ID); err != nil {
			return nil, err
		}
	}
	return lease, nil
}

func verifyLease(ctx context.Context, db *DB, id int) error {
	d, err := deviceForLease(db, id)
	if err == nil {
		err = verifyAssignmentContext(ctx, d)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = ensureActive(db, id, "Android device verification")
	}
	if err != nil {
		if _, cleanupErr := release(db, id, false, "assignment"); cleanupErr != nil {
			return cleanupErr
		}
	}
	return err
}

func (t *ticket) await(ctx context.Context, db *DB, deadline time.Time) (*Lease, error) {
	var watch registryWatch
	defer watch.close()
	tried := map[int]bool{}
	told := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lease, err := t.attempt(ctx, db)
		if err != nil || lease != nil {
			return lease, err
		}
		if time.Until(deadline) > 0 {
			progress, e := cleanDue(db, "acquire", 0, &t.selector, tried, time.Now().Add(min(30*time.Second, time.Until(deadline))))
			if e != nil {
				return nil, e
			}
			t.contended = t.contended || progress.contended
			if progress.attempted {
				continue
			}
		}
		if time.Until(deadline) <= 0 {
			return nil, exitError{75, fmt.Sprintf("no %s device became free in %s", t.kind, t.waitText)}
		}
		if !told {
			watch = watchRegistry()
			if err = t.waiting(db); err != nil {
				return nil, err
			}
			told = true
			continue
		}
		if err = watch.wait(ctx, db, deadline, t.contended); err != nil {
			return nil, err
		}
	}
}
