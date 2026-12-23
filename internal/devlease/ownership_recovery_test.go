package devlease

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func ownershipRecoveryCommand(t *testing.T) (string, string) {
	t.Helper()
	root := backendTestEnv(t)
	marker := filepath.Join(root, "command-started")
	t.Setenv("OWNERSHIP_RECOVERY_MARKER", marker)
	command := filepath.Join(root, "bin", "work")
	backendTestTool(t, command, `printf 'started\n' >> "$OWNERSHIP_RECOVERY_MARKER"`)
	return command, marker
}

func ownershipRecoveryNotStarted(t *testing.T, marker string) {
	t.Helper()
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("work ran before authorization: marker error=%v", err)
	}
	if records := ownedTestGroups(t, 1); len(records) != 0 {
		t.Fatalf("aborted launch retained ownership: %v", records)
	}
}

func ownershipRecoveryLease(t *testing.T, db *DB) *Lease {
	t.Helper()
	historyTestExec(t, db, "INSERT INTO leases(id,device_id,holder,acquired_at,expires_at) VALUES(1,1,'recovery',?,?)", now(), now()+60)
	lease, err := leaseView(db, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	return lease
}

func TestOwnershipRecoveryCorruptRecordNeedsFreeLifetimeToken(t *testing.T) {
	for _, payload := range []string{"{invalid", "{}"} {
		t.Run(payload, func(t *testing.T) {
			backendTestEnv(t)
			record := stateFile("process-1-incomplete.json")
			if err := os.WriteFile(record, []byte(payload), 0o600); err != nil {
				t.Fatal(err)
			}
			token, err := os.OpenFile(ownedTokenPath(record), os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer closeOwnedFile(token)
			if err := unix.Flock(int(token.Fd()), unix.LOCK_EX); err != nil {
				t.Fatal(err)
			}
			if busy, err := ownedBusy(1); err != nil || !busy {
				t.Fatalf("corrupt publication hid its lifetime token: busy=%v error=%v", busy, err)
			}
			if err := stopOwned(1, time.Now().Add(-time.Second)); err == nil || !strings.Contains(err.Error(), "has not stopped") {
				t.Fatalf("expired cleanup budget discarded live ownership: %v", err)
			}
			if data, err := os.ReadFile(record); err != nil || string(data) != payload {
				t.Fatalf("failed cleanup changed publication: %q, %v", data, err)
			}
			if err := unix.Flock(int(token.Fd()), unix.LOCK_UN); err != nil {
				t.Fatal(err)
			}
			if busy, err := ownedBusy(1); err != nil || busy {
				t.Fatalf("free corrupt publication remained busy: busy=%v error=%v", busy, err)
			}
			for _, path := range []string{record, ownedTokenPath(record)} {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("stale publication was not pruned: %s: %v", path, err)
				}
			}
		})
	}
}

func TestOwnershipRecoveryUnreadableTokenCannotProveDeviceFree(t *testing.T) {
	backendTestEnv(t)
	record := stateFile("process-1-incomplete.json")
	if err := os.WriteFile(record, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A directory fails even when the runner can bypass permission bits.
	if err := os.Mkdir(ownedTokenPath(record), 0o700); err != nil {
		t.Fatal(err)
	}
	if busy, err := ownedBusy(1); err == nil || busy {
		t.Fatalf("unreadable lifetime token did not fail closed: busy=%v error=%v", busy, err)
	}
	if err := stopOwned(1, time.Now().Add(time.Second)); err == nil {
		t.Fatal("release discarded ownership with an unreadable token")
	}
	if data, err := os.ReadFile(record); err != nil || string(data) != "{}" {
		t.Fatalf("failed release lost publication: %q, %v", data, err)
	}
}

func TestOwnershipRecoveryFreeTokenDoesNotHideLiveOrphanGroup(t *testing.T) {
	backendTestEnv(t)
	executable, environment := ownedTestEnvironment(t)
	listener, socket := ownedTestListener(t)
	command := exec.Command(executable, "__owned_fixture", "wait", socket)
	command.Env = environment
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ownedTestKill(t, command) })
	ownedTestReady(t, listener)
	record := stateFile("process-1-orphan.json")
	if err := publishOwned(record, command.Process.Pid); err != nil {
		t.Fatal(err)
	}
	// Model a lost token publication while the original group is still live.
	if busy, err := ownedBusy(1); err != nil || !busy {
		t.Fatalf("a free token hid a live orphan: busy=%v error=%v", busy, err)
	}
	if err := stopOwned(1, time.Now().Add(time.Second)); err == nil || !strings.Contains(err.Error(), "token is unavailable") {
		t.Fatalf("release trusted an unheld replacement token: %v", err)
	}
	if err := command.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("unconfirmed group was signaled: %v", err)
	}
	if _, err := os.Stat(record); err != nil {
		t.Fatalf("unresolved orphan lost its publication: %v", err)
	}
}

func TestOwnershipRecoveryLaunchGateCannotBeReopened(t *testing.T) {
	command, marker := ownershipRecoveryCommand(t)
	process, err := startOwned([]string{command}, 1, time.Now().Add(5*time.Second), os.Environ(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ownedTestFinish(t, process) })
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	if err := process.Start(); err == nil || !strings.Contains(err.Error(), "gate is already closed") {
		t.Fatalf("a second launch was accepted: %v", err)
	}
	select {
	case <-process.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("authorized command did not finish")
	}
	code, outcome, err := process.Finish(false)
	if err != nil || code != 0 || outcome == nil || outcome.Reason != "command-exited" {
		t.Fatalf("authorized launch: code=%d outcome=%+v error=%v", code, outcome, err)
	}
	if err := process.Start(); err == nil || !strings.Contains(err.Error(), "gate is already closed") {
		t.Fatalf("finished ownership accepted another launch: %v", err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "started\n" {
		t.Fatalf("work must run exactly once: %q, %v", data, err)
	}
}

func TestOwnershipRecoveryExpiredClosedGateNeverStartsWork(t *testing.T) {
	command, marker := ownershipRecoveryCommand(t)
	process, err := startOwned([]string{command}, 1, time.Now().Add(-time.Second), os.Environ(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ownedTestFinish(t, process) })
	select {
	case <-process.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("closed launch gate disabled the observer deadline")
	}
	if err := process.Start(); err == nil {
		t.Fatal("an exited observer accepted authorization")
	}
	code, outcome, err := process.Finish(false)
	if err != nil || code != 124 || outcome == nil || outcome.Reason != "expired" || outcome.StartedAt != nil || outcome.RuntimeSeconds != nil {
		t.Fatalf("expired gate: code=%d outcome=%+v error=%v", code, outcome, err)
	}
	ownershipRecoveryNotStarted(t, marker)
}

func TestOwnershipRecoveryRunAbortsBeforeOpeningGate(t *testing.T) {
	for _, scenario := range []string{"canceled-execution", "canceled-gate", "released-lease", "expired-lease", "deleted-lease"} {
		t.Run(scenario, func(t *testing.T) {
			command, marker := ownershipRecoveryCommand(t)
			db := historyTestDB(t)
			lease := ownershipRecoveryLease(t, db)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			want := "lease ended during command startup"
			switch scenario {
			case "canceled-execution", "canceled-gate":
				cancel()
			case "released-lease":
				historyTestExec(t, db, "UPDATE leases SET released_at=? WHERE id=1", now())
			case "expired-lease":
				historyTestExec(t, db, "UPDATE leases SET expires_at=? WHERE id=1", now()-1)
			case "deleted-lease":
				historyTestExec(t, db, "DELETE FROM leases WHERE id=1")
				want = "no lease 1"
			}
			var err error
			if scenario == "canceled-execution" || scenario == "deleted-lease" {
				_, _, err = executeLease(ctx, db, reservation{run: true, ttl: 30}, []string{command}, lease, false)
			} else {
				_, _, err = runCommand(ctx, db, 1, 1, time.Now().Add(5*time.Second), []string{command}, os.Environ())
			}
			if strings.HasPrefix(scenario, "canceled-") {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("lost cancellation: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("lost lease did not prevent launch: %v", err)
			}
			ownershipRecoveryNotStarted(t, marker)
			lock, err := lockDevice(1, 0)
			if err != nil || lock == nil {
				t.Fatalf("aborted launch retained its device lock: lock=%v error=%v", lock, err)
			}
			closeOwnedFile(lock)
		})
	}
}

func TestOwnershipRecoveryRunAndBootRespectUnavailableDeviceLock(t *testing.T) {
	for _, operation := range []string{"run", "boot"} {
		for _, obstruction := range []string{"held", "unreadable"} {
			t.Run(operation+"/"+obstruction, func(t *testing.T) {
				command, marker := ownershipRecoveryCommand(t)
				db := historyTestDB(t)
				ownershipRecoveryLease(t, db)
				if obstruction == "held" {
					lock, err := lockDevice(1, 0)
					if err != nil || lock == nil {
						t.Fatalf("hold device lock: lock=%v error=%v", lock, err)
					}
					defer closeOwnedFile(lock)
				} else if err := os.Mkdir(stateFile("device-1.lock"), 0o700); err != nil {
					t.Fatal(err)
				}
				var err error
				if operation == "boot" {
					err = boot(context.Background(), db, 1, Device{ID: 1, Kind: "ios", NativeID: "test"})
				} else {
					// An already elapsed budget makes contention a single probe.
					_, _, err = runCommand(context.Background(), db, 1, 1, time.Now().Add(-time.Second), []string{command}, os.Environ())
				}
				if err == nil {
					t.Fatal("device operation ignored its unavailable lock")
				}
				if obstruction == "held" && !strings.Contains(err.Error(), "device operation still in progress") {
					t.Fatalf("contention lost its actionable diagnostic: %v", err)
				}
				ownershipRecoveryNotStarted(t, marker)
			})
		}
	}
}

func TestOwnershipRecoveryBootRefusesEndedLeaseBeforeSDK(t *testing.T) {
	command, marker := ownershipRecoveryCommand(t)
	db := historyTestDB(t)
	ownershipRecoveryLease(t, db)
	// Any accidental SDK invocation would leave the same observable marker.
	backendTestTool(t, filepath.Join(filepath.Dir(command), "xcrun"), `printf 'sdk\n' >> "$OWNERSHIP_RECOVERY_MARKER"`)
	historyTestExec(t, db, "UPDATE leases SET released_at=? WHERE id=1", now())
	if err := boot(context.Background(), db, 1, Device{ID: 1, Kind: "ios", NativeID: "test"}); err == nil || !strings.Contains(err.Error(), "lease ended before boot") {
		t.Fatalf("boot accepted an ended lease: %v", err)
	}
	ownershipRecoveryNotStarted(t, marker)
	lock, err := lockDevice(1, 0)
	if err != nil || lock == nil {
		t.Fatalf("refused boot retained its lock: lock=%v error=%v", lock, err)
	}
	closeOwnedFile(lock)
}

func TestOwnershipRecoveryInvalidInheritedDeadlineCannotLaunch(t *testing.T) {
	for _, deadline := range []string{"not-a-number", "NaN", "+Inf", "-Inf"} {
		t.Run(deadline, func(t *testing.T) {
			command, marker := ownershipRecoveryCommand(t)
			db := historyTestDB(t)
			lease := ownershipRecoveryLease(t, db)
			t.Setenv("DEVLEASE_RUN_DEADLINE", deadline)
			_, _, err := executeLease(context.Background(), db, reservation{run: true, ttl: 30}, []string{command}, lease, true)
			if err == nil || !strings.Contains(err.Error(), "INHERITED_LEASE_REFUSED: invalid enclosing run deadline") {
				t.Fatalf("invalid deadline authorized borrowed work: %v", err)
			}
			ownershipRecoveryNotStarted(t, marker)
			if err := ensureActive(db, 1, "deadline refusal"); err != nil {
				t.Fatalf("borrower changed its enclosing lease: %v", err)
			}
		})
	}
}

func TestOwnershipRecoveryEnclosingDeadlineCannotBeExtended(t *testing.T) {
	command, marker := ownershipRecoveryCommand(t)
	db := historyTestDB(t)
	lease := ownershipRecoveryLease(t, db)
	t.Setenv("DEVLEASE_RUN_DEADLINE", "0")
	code, outcome, err := executeLease(context.Background(), db, reservation{run: true, ttl: 30}, []string{command}, lease, true)
	if err != nil || code != 124 || outcome == nil || outcome.Reason != "expired" {
		t.Fatalf("expired enclosing run was renewed: code=%d outcome=%+v error=%v", code, outcome, err)
	}
	ownershipRecoveryNotStarted(t, marker)
	if err := ensureActive(db, 1, "borrowed deadline"); err != nil {
		t.Fatalf("borrowed timeout ended its enclosing lease: %v", err)
	}
}

func TestOwnershipRecoveryTopLevelRunIgnoresUntrustedInheritedDeadline(t *testing.T) {
	command, marker := ownershipRecoveryCommand(t)
	db := historyTestDB(t)
	lease := ownershipRecoveryLease(t, db)
	t.Setenv("DEVLEASE_RUN_DEADLINE", "not-a-number")
	code, outcome, err := executeLease(context.Background(), db, reservation{run: true, ttl: 5}, []string{command}, lease, false)
	if err != nil || code != 0 || outcome == nil || outcome.Reason != "command-exited" {
		t.Fatalf("unborrowed run trusted inherited deadline: code=%d outcome=%+v error=%v", code, outcome, err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "started\n" {
		t.Fatalf("top-level work did not complete: %q, %v", data, err)
	}
}
