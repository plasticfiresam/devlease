package devlease

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func deviceForLease(db *DB, id int) (Device, error) {
	r, err := db.One("SELECT d.* FROM devices d JOIN leases l ON l.device_id=d.id WHERE l.id=?", id)
	if err == nil && r == nil {
		return Device{}, bad("no lease %d", id)
	}
	return deviceFromRow(r), err
}

func ensureActive(db *DB, id int, stage string) error {
	r, err := db.One("SELECT 1 FROM leases WHERE id=? AND released_at IS NULL AND expires_at>?", id, now())
	if err != nil {
		return err
	}
	if r == nil {
		return fmt.Errorf("lease ended during %s; acquire again", stage)
	}
	return nil
}

// boot holds the device lock across the SDK call, but no database lock.
// A concurrent release invalidates the assignment even if the SDK succeeded.
func boot(ctx context.Context, db *DB, id int, d Device) error {
	lock, err := lockDevice(d.ID, 0)
	if err != nil {
		return err
	}
	if lock == nil {
		return fmt.Errorf("device operation still in progress; inspect devlease status --json")
	}
	defer lock.Close()
	r, err := db.One("SELECT expires_at FROM leases WHERE id=? AND released_at IS NULL AND expires_at>?", id, now())
	if err != nil {
		return err
	}
	if r == nil {
		return fmt.Errorf("lease ended before boot; acquire again")
	}
	startErr := bootDeviceContext(ctx, d, lock, time.Now().Add(min(300*time.Second, seconds(r.F("expires_at")-now()))))
	if startErr == nil {
		startErr = ensureActive(db, id, "boot")
	}
	name := "boot-completed"
	if startErr != nil {
		name = "boot-failed"
	}
	if err = db.Tx(func() error { return event(db, id, name, nil) }); err != nil {
		return err
	}
	return startErr
}

// inherited requires a live matching ancestor, not just an environment value.
func inherited(db *DB, s selector, value string) (*Lease, error) {
	refused := bad("INHERITED_LEASE_REFUSED: the id does not identify a live compatible ancestor run; no queue or device action was started. Next: return to the owning run and check devlease status --json; if it ended or the request differs, start a separate top-level run after leaving its environment.")
	id, err := strconv.Atoi(value)
	if err != nil {
		return nil, refused
	}
	r, err := db.One("SELECT pid,pid_start FROM leases WHERE id=? AND run_owner=1", id)
	if err != nil {
		return nil, err
	}
	pid, start := r.I("pid"), r.S("pid_start")
	if !liveAncestor(pid, start) {
		return nil, refused
	}
	overrides := loadSerialOverrides()
	var lease *Lease
	err = db.Tx(func() error {
		d, err := db.One(`SELECT d.* FROM leases l JOIN devices d ON d.id=l.device_id WHERE l.id=? AND l.run_owner=1 AND l.pid=? AND l.pid_start=? AND l.released_at IS NULL AND l.expires_at>? AND d.present=1`, id, pid, start, now())
		if err != nil {
			return err
		}
		if d == nil || !s.matches(deviceFromRow(d)) {
			return refused
		}
		lease, err = leaseView(db, id, overrides)
		return err
	})
	return lease, err
}

func liveAncestor(owner int, birth string) bool {
	if owner <= 1 || birth == "" {
		return false
	}
	for pid, start := range liveAncestors(time.Second) {
		if pid == owner {
			return start == birth
		}
	}
	return false
}

// Walk the same bounded chain for run inheritance and hook authorization.
// A missing link is not evidence that a different process owns the lease.
func liveAncestors(budget time.Duration) iter.Seq2[int, string] {
	return func(yield func(int, string) bool) {
		deadline := time.Now().Add(budget)
		pid := os.Getppid()
		for n := 0; n < 128 && pid > 1 && time.Until(deadline) > 0; n++ {
			parent, start, zombie, ok := processInfo(pid, min(time.Until(deadline), 200*time.Millisecond))
			if !ok || zombie || !yield(pid, start) {
				return
			}
			pid = parent
		}
	}
}

// Nested runs exchange an absolute system monotonic deadline, not Go's
// process-relative monotonic component or a renewable registry expiration.
func monotonic() (float64, error) {
	var ts unix.Timespec
	if err := unix.ClockGettime(monotonicClock, &ts); err != nil {
		return 0, fmt.Errorf("read monotonic deadline clock: %w", err)
	}
	return float64(ts.Sec) + float64(ts.Nsec)/1e9, nil
}

type interruption syscall.Signal

// Error identifies the signal that caused cancellation.
func (s interruption) Error() string { return syscall.Signal(s).String() }

// runReservation installs cancellation before entering the queue so that one
// signal has the same exit semantics during waiting, boot and command execution.
func runReservation(db *DB, r reservation, command []string) (int, error) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	go func() {
		select {
		case s := <-signals:
			cancel(interruption(s.(syscall.Signal)))
		case <-ctx.Done():
		}
	}()
	return reserveAndRun(ctx, db, r, command)
}

func reserveAndRun(ctx context.Context, db *DB, r reservation, command []string) (code int, err error) {
	if err = checkTTL(db, r.ttl); err != nil {
		return 0, err
	}
	value, borrowed := os.LookupEnv("DEVLEASE_LEASE")
	borrowed = borrowed && r.run
	var lease *Lease
	if borrowed {
		lease, err = inherited(db, r.selector, value)
	} else {
		lease, err = acquire(ctx, db, r)
	}
	var outcome *RunOutcome
	var runID int
	defer func() {
		// Freeze the outcome before journaling and release. A signal while
		// shutdown is in progress must not change the command's exit code.
		cause := context.Cause(ctx)
		var sig interruption
		interrupted := errors.As(cause, &sig)
		if interrupted {
			code = 128 + int(sig)
			if errors.Is(err, context.Canceled) {
				err = nil
			}
		}
		if lease == nil {
			return
		}
		if runID != 0 {
			if e := runFinished(db, runID, finalOutcome(outcome, sig, err)); e != nil && err == nil {
				err = e
			}
		}
		if !borrowed && (r.run || err != nil || cause != nil) {
			source := "run"
			if !r.run {
				source = "boot-failed"
			}
			result, e := release(db, lease.ID, true, source)
			if e != nil && err == nil {
				err = e
			}
			if result != nil && result.CleanupPending && code == 0 {
				code = 1
			}
		}
	}()
	if err != nil {
		return 0, err
	}
	if r.run {
		runID, err = runCreated(db, lease.ID, borrowed)
		if err != nil {
			return 0, err
		}
	}
	code, outcome, err = executeLease(ctx, db, r, command, lease, borrowed)
	return code, err
}

// Preserve the supervisor's timing information even when the owner received
// a signal. A failed launch may have no supervisor result at all.
func finalOutcome(outcome *RunOutcome, sig interruption, err error) *RunOutcome {
	if sig != 0 {
		if outcome == nil {
			outcome = &RunOutcome{}
		}
		outcome.Reason, outcome.ExitCode, outcome.Signal = "interrupted", intPtr(128+int(sig)), intPtr(int(sig))
	} else if err != nil && outcome == nil {
		return &RunOutcome{Reason: "startup-error", ExitCode: intPtr(1)}
	}
	return outcome
}

func executeLease(ctx context.Context, db *DB, r reservation, command []string, lease *Lease, borrowed bool) (int, *RunOutcome, error) {
	id := lease.ID
	budget := min(r.ttl, lease.ExpiresAt-now())
	start, err := monotonic()
	if err != nil {
		return 1, nil, err
	}
	if inherited, ok := os.LookupEnv("DEVLEASE_RUN_DEADLINE"); ok && borrowed {
		end, e := strconv.ParseFloat(inherited, 64)
		if e != nil || math.IsNaN(end) || math.IsInf(end, 0) {
			return 0, nil, bad("INHERITED_LEASE_REFUSED: invalid enclosing run deadline; Next: return to the owning run")
		}
		budget = min(budget, end-start)
	}
	deadline := time.Now().Add(seconds(max(0, budget)))
	d, err := deviceForLease(db, id)
	if err != nil {
		return 0, nil, err
	}
	if r.boot && !borrowed {
		if err = boot(ctx, db, id, d); err != nil {
			return 1, nil, fmt.Errorf("could not boot %s: %w", lease.Device, err)
		}
	}
	if err = ctx.Err(); err != nil {
		return 0, nil, err
	}
	if !r.run {
		return 0, nil, emit(lease)
	}
	if lease.Serial == nil {
		return 1, nil, fmt.Errorf("lease %d has no assigned device serial", id)
	}
	env := append(os.Environ(), "DEVLEASE_DEVICE="+lease.NativeID, "DEVLEASE_SERIAL="+*lease.Serial,
		"DEVLEASE_LEASE="+strconv.Itoa(id), "DEVLEASE_RUN_DEADLINE="+strconv.FormatFloat(start+budget, 'f', -1, 64))
	return runCommand(ctx, db, id, d.ID, deadline, command, env)
}

// runCommand publishes ownership before releasing the start gate. The
// command cannot run if its lease has already been released while spawning.
func runCommand(ctx context.Context, db *DB, id, deviceID int, deadline time.Time, args, env []string) (int, *RunOutcome, error) {
	lock, err := lockDevice(deviceID, min(time.Second, time.Until(deadline)))
	if err != nil {
		return 1, nil, err
	}
	if lock == nil {
		return 1, nil, fmt.Errorf("device operation still in progress; inspect devlease status --json")
	}
	child, err := startOwned(args, deviceID, deadline, env, nil)
	if err == nil {
		err = db.Tx(func() error {
			if err := ensureActive(db, id, "command startup"); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			return child.Start()
		})
	}
	if err != nil {
		if child != nil {
			_, _, _ = child.Finish(false) // Preserve the startup failure.
		}
		lock.Close()
		return 1, nil, err
	}
	lock.Close()
	// The observer owns its own deadline too. This timer protects against a
	// stopped observer; the unreaped group leader pins the PGID until Finish.
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	expired := false
	select {
	case <-child.Done():
	case <-ctx.Done():
		var s interruption
		if errors.As(context.Cause(ctx), &s) {
			// A concurrently exited observer may already be gone. Finish
			// still stops the pinned group and verifies cleanup below.
			_ = child.Signal(syscall.Signal(s))
		}
	case <-timer.C:
		expired = true
		fmt.Fprintf(os.Stderr, "devlease: lease %d ran out, stopping the command\n", id)
	}
	if expired || ctx.Err() != nil {
		// Give the observer a bounded opportunity to record the outcome and
		// forward the signal. A stopped observer must never suspend the TTL.
		select {
		case <-child.Done():
		case <-time.After(750 * time.Millisecond):
		}
	}
	lock, err = lockDevice(deviceID, 30*time.Second)
	if err != nil {
		return 1, nil, err
	}
	if lock == nil {
		return 1, nil, fmt.Errorf("owned process cleanup is still locked; retry release")
	}
	defer lock.Close()
	code, result, err := child.Finish(false)
	if expired {
		if result == nil {
			result = &RunOutcome{}
		}
		result.Reason, result.ExitCode, result.Signal = "expired", intPtr(124), nil
		code = 124
	}
	return code, result, err
}
