package devlease

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "__supervise":
			if len(os.Args) > 3 && os.Args[3] == "startup" && os.Getenv("DEVLEASE_TEST_KILLED_DETACH") == "1" {
				os.Exit(ownedKilledDetachFixture(os.Args[2:]))
			}
			os.Exit(supervise(os.Args[2:]))
		case "__owned_fixture":
			os.Exit(ownedFixture(os.Args[2:]))
		}
	}
	os.Exit(m.Run())
}

func ownedFixture(args []string) int {
	if args[0] == "owner" {
		executable, err := os.Executable()
		if err != nil {
			return 91
		}
		process, err := startOwned([]string{executable, "__owned_fixture", "wait", args[1]}, 14,
			time.Now().Add(5*time.Second), os.Environ(), nil)
		if err != nil {
			return 92
		}
		connection, err := net.Dial("unix", args[1])
		if err != nil {
			return 93
		}
		defer ownedTestClose(connection)
		if _, err := fmt.Fprintf(connection, "%d %d\n", os.Getpid(), process.process.Pid); err != nil {
			return 95
		}
		var message [1]byte
		if _, err := io.ReadFull(connection, message[:]); err == nil && message[0] == 'S' {
			if err := process.Start(); err != nil {
				return 94
			}
			_, _ = io.Copy(io.Discard, connection) // Fixture runs until peer EOF or disconnect.
		}
		if _, _, err := process.Finish(false); err != nil {
			return 96
		}
		return 0
	}
	if args[0] == "exit" {
		code, err := strconv.Atoi(args[1])
		if err != nil {
			return 97
		}
		return code
	}
	signal.Ignore(syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	connection, err := net.Dial("unix", args[1])
	if err != nil {
		return 90
	}
	defer ownedTestClose(connection)
	if _, err := fmt.Fprintf(connection, "%d %d\n", os.Getpid(), os.Getppid()); err != nil {
		return 98
	}
	_, _ = io.Copy(io.Discard, connection) // Fixture runs until peer EOF or disconnect.
	return 0
}

// ownedKilledDetachFixture crashes after publishing a successful handoff while
// its child still holds the lifetime token in the observer's process group.
func ownedKilledDetachFixture(args []string) int {
	owner := os.NewFile(3, "owned-owner")
	token := os.NewFile(4, "owned-token")
	result := os.NewFile(5, "owned-result")
	for _, fd := range []int{3, 4, 5} {
		unix.CloseOnExec(fd)
	}
	var message [1]byte
	if _, err := io.ReadFull(owner, message[:]); err != nil || ownedMessage(message[0]) != ownedStart {
		return 91
	}
	child := exec.Command(args[3], args[4:]...)
	child.ExtraFiles = []*os.File{token}
	if err := child.Start(); err != nil {
		return 92
	}
	if _, err := io.ReadFull(owner, message[:]); err != nil || ownedMessage(message[0]) != ownedDetach {
		return 93
	}
	if err := json.NewEncoder(result).Encode(RunOutcome{Reason: "detached", ExitCode: intPtr(0)}); err != nil {
		return 94
	}
	ownedTestClose(result)
	if err := unix.Kill(os.Getpid(), unix.SIGKILL); err != nil {
		return 95
	}
	select {}
}

// ownedTestClose is best effort because tests deliberately close endpoints twice
// while exercising owner EOF and cleanup after failures.
func ownedTestClose(closer io.Closer) {
	_ = closer.Close()
}

func ownedTestFinish(t *testing.T, process *ownedProcess) {
	t.Helper()
	if _, _, err := process.Finish(false); err != nil {
		t.Errorf("cleanup owned process: %v", err)
	}
}

func ownedTestGroups(t *testing.T, id int) []string {
	t.Helper()
	records, err := ownedGroups(id)
	if err != nil {
		t.Fatal(err)
	}
	return records
}

func ownedTestWait(t *testing.T, command *exec.Cmd) {
	t.Helper()
	err := command.Wait()
	var exitError *exec.ExitError
	if err != nil && !errors.As(err, &exitError) {
		t.Errorf("wait fixture: %v", err)
	}
}

func ownedTestKill(t *testing.T, command *exec.Cmd) {
	t.Helper()
	if err := command.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("kill fixture: %v", err)
	}
	// The fixture may already have been reaped explicitly.
	if command.ProcessState == nil {
		ownedTestWait(t, command)
	}
}

func ownedTestEnvironment(t *testing.T) (string, []string) {
	t.Helper()
	t.Setenv("DEVLEASE_DIR", t.TempDir())
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return executable, os.Environ()
}

func ownedTestListener(t *testing.T) (*net.UnixListener, string) {
	t.Helper()
	// Keep the socket path below Darwin's sockaddr_un limit.
	directory, err := os.MkdirTemp("", "dlp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(directory); err != nil {
			t.Errorf("remove socket directory: %v", err)
		}
	})
	path := filepath.Join(directory, "s")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ownedTestClose(listener) })
	return listener, path
}

func ownedTestReady(t *testing.T, listener *net.UnixListener) (net.Conn, int) {
	t.Helper()
	if err := listener.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	connection, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ownedTestClose(connection) })
	if err := connection.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var pid, parent int
	if _, err := fmt.Fscanln(connection, &pid, &parent); err != nil {
		t.Fatal(err)
	}
	return connection, pid
}

func ownedTestProcess(t *testing.T, device int, lock *os.File) (*ownedProcess, net.Conn, int) {
	t.Helper()
	executable, environment := ownedTestEnvironment(t)
	listener, socket := ownedTestListener(t)
	process, err := startOwned([]string{executable, "__owned_fixture", "wait", socket}, device,
		time.Now().Add(5*time.Second), environment, lock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ownedTestFinish(t, process) })
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	connection, pid := ownedTestReady(t, listener)
	return process, connection, pid
}

func ownedTestOwner(t *testing.T) (*exec.Cmd, *net.UnixListener, net.Conn, int) {
	t.Helper()
	executable, environment := ownedTestEnvironment(t)
	listener, socket := ownedTestListener(t)
	command := exec.Command(executable, "__owned_fixture", "owner", socket)
	command.Env = environment
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ownedTestKill(t, command) })
	if err := listener.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	connection, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ownedTestClose(connection) })
	if err := connection.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var owner, observer int
	if _, err := fmt.Fscanln(connection, &owner, &observer); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := stopOwned(14, time.Now().Add(2*time.Second)); err != nil {
			t.Errorf("stop orphan: %v", err)
		}
	})
	return command, listener, connection, observer
}

// EOF and the last token close can precede the kernel retiring the orphan's
// process group. Only ESRCH proves it exited without help from test cleanup.
func ownedTestAwaitGroupExit(t *testing.T, pgid int) {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		exists, err := ownedGroupExists(pgid)
		if err != nil {
			t.Fatal(err)
		}
		if !exists {
			return
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatalf("orphaned process group %d survived owner death", pgid)
		}
	}
}

func TestOwnedKilledOwnerBeforeGateCannotLaunchWork(t *testing.T) {
	owner, listener, _, observer := ownedTestOwner(t)
	if err := owner.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	ownedTestWait(t, owner)
	records := ownedTestGroups(t, 14)
	if len(records) != 1 {
		t.Fatalf("gated process did not publish ownership: %v", records)
	}
	if err := waitOwnedToken(records[0], time.Now().Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	ownedTestAwaitGroupExit(t, observer)
	if err := listener.SetDeadline(time.Now().Add(30 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if connection, err := listener.Accept(); err == nil {
		ownedTestClose(connection)
		t.Fatal("SIGKILL before the launch gate nevertheless started work")
	}
}

func TestOwnedKilledOwnerDoesNotLeaveSignalIgnoringOrphans(t *testing.T) {
	owner, listener, control, observer := ownedTestOwner(t)
	if _, err := control.Write([]byte{'S'}); err != nil {
		t.Fatal(err)
	}
	connection, _ := ownedTestReady(t, listener)
	if err := owner.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	ownedTestWait(t, owner)
	if err := connection.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	if _, err := connection.Read(one[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("SIGKILL owner left a live orphan: %v", err)
	}
	ownedTestAwaitGroupExit(t, observer)
}

func TestOwnedOwnerAndObserverCrashRetainsRecoverableOwnership(t *testing.T) {
	owner, listener, control, observer := ownedTestOwner(t)
	if _, err := control.Write([]byte{'S'}); err != nil {
		t.Fatal(err)
	}
	connection, _ := ownedTestReady(t, listener)
	if err := syscall.Kill(observer, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	if err := owner.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	ownedTestWait(t, owner)
	if err := syscall.Kill(observer, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if busy, err := ownedBusy(14); err != nil || !busy {
		t.Fatalf("double crash lost surviving ownership: busy=%v error=%v", busy, err)
	}
	if err := stopOwned(14, time.Now().Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := connection.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	if _, err := connection.Read(one[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("double-crash recovery left a live command: %v", err)
	}
	if records := ownedTestGroups(t, 14); len(records) != 0 {
		t.Fatalf("recovered ownership was not forgotten: %v", records)
	}
}

func TestOwnedDoneRetainsLeaderUntilFinish(t *testing.T) {
	executable, environment := ownedTestEnvironment(t)
	process, err := startOwned([]string{executable, "__owned_fixture", "exit", "23"}, 1,
		time.Now().Add(2*time.Second), environment, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ownedTestFinish(t, process) })
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-process.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("command exit did not notify its owner")
	}
	if _, err := waitOwnedExit(process.process.Pid); err != nil {
		t.Fatalf("Done reaped the process-group anchor: %v", err)
	}
	code, outcome, err := process.Finish(false)
	if err != nil || code != 23 || outcome == nil || outcome.Reason != "command-exited" || outcome.ExitCode == nil || *outcome.ExitCode != 23 {
		t.Fatalf("finish: code=%d outcome=%v error=%v", code, outcome, err)
	}
	if _, err := waitOwnedExit(process.process.Pid); !errors.Is(err, syscall.ECHILD) {
		t.Fatal("Finish did not reap the observer")
	}
	if err := process.Signal(0); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("finished ownership allowed a signal to a reusable PID: %v", err)
	}
}

func TestOwnedFinishKillsStoppedObserver(t *testing.T) {
	process, _, _ := ownedTestProcess(t, 2, nil)
	if err := process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	select {
	case <-process.Done():
		t.Fatal("a stop was reported as observer death")
	case <-time.After(30 * time.Millisecond):
	}
	started := time.Now()
	if _, _, err := process.Finish(false); err != nil {
		t.Fatal(err)
	}
	if time.Since(started) > 3*time.Second {
		t.Fatal("a stopped observer disabled bounded cleanup")
	}
	if records := ownedTestGroups(t, 2); len(records) != 0 {
		t.Fatalf("cleanup left ownership records: %v", records)
	}
}

func TestOwnedClosedLaunchGateNeverStartsWork(t *testing.T) {
	executable, environment := ownedTestEnvironment(t)
	listener, socket := ownedTestListener(t)
	process, err := startOwned([]string{executable, "__owned_fixture", "wait", socket}, 3,
		time.Now().Add(2*time.Second), environment, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Closing the owner endpoint is also what happens on owner SIGKILL.
	closeOwnedFile(process.pipe)
	select {
	case <-process.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("a disconnected launch gate kept its observer alive")
	}
	code, outcome, err := process.Finish(false)
	if err != nil || code != 125 || outcome == nil || outcome.Reason != "owner-disconnected" {
		t.Fatalf("finish: code=%d outcome=%v error=%v", code, outcome, err)
	}
	if err := listener.SetDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if connection, err := listener.Accept(); err == nil {
		ownedTestClose(connection)
		t.Fatal("work started without an opened launch gate")
	}
}

func TestOwnedLostObserverKeepsTokenUntilGroupCleanup(t *testing.T) {
	process, connection, _ := ownedTestProcess(t, 4, nil)
	if err := process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	select {
	case <-process.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("observer kill did not notify owner")
	}
	busy, err := ownedBusy(4)
	if err != nil || !busy {
		t.Fatalf("lost observer made its surviving command reusable: busy=%v error=%v", busy, err)
	}
	if err := stopOwned(4, time.Now().Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := connection.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	if _, err := connection.Read(one[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("owned command survived group cleanup: %v", err)
	}
	if _, _, err := process.Finish(false); err != nil {
		t.Fatal(err)
	}
}

func TestOwnedMissingTokenNeverAuthorizesUnknownGroup(t *testing.T) {
	executable, _ := ownedTestEnvironment(t)
	listener, socket := ownedTestListener(t)
	command := exec.Command(executable, "__owned_fixture", "wait", socket)
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ownedTestKill(t, command) })
	ownedTestReady(t, listener)
	record := filepath.Join(stateDir(), "process-5-unknown.json")
	payload, err := json.Marshal(map[string]int{"pgid": command.Process.Pid})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := stopOwned(5, time.Now().Add(time.Second)); err == nil || !strings.Contains(err.Error(), "token is unavailable") {
		t.Fatalf("unknown ownership was not refused: %v", err)
	}
	if err := command.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("unknown process was killed: %v", err)
	}
}

func TestOwnedOwnerEOFStopsSignalIgnoringCommand(t *testing.T) {
	process, connection, _ := ownedTestProcess(t, 7, nil)
	closeOwnedFile(process.pipe)
	select {
	case <-process.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("orphaned observer did not finish")
	}
	if err := connection.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	if _, err := connection.Read(one[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("signal-ignoring command survived owner EOF: %v", err)
	}
	if _, _, err := process.Finish(false); err != nil {
		t.Fatal(err)
	}
}

func TestOwnedObserverEnforcesDeadlineWithoutOwnerActivity(t *testing.T) {
	executable, environment := ownedTestEnvironment(t)
	listener, socket := ownedTestListener(t)
	process, err := startOwned([]string{executable, "__owned_fixture", "wait", socket}, 8,
		time.Now().Add(300*time.Millisecond), environment, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ownedTestFinish(t, process) })
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	ownedTestReady(t, listener)
	select {
	case <-process.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("observer failed to enforce its own deadline")
	}
	code, outcome, err := process.Finish(false)
	if err != nil || code != 124 || outcome == nil || outcome.Reason != "expired" {
		t.Fatalf("expiry: code=%d outcome=%v error=%v", code, outcome, err)
	}
}

func TestOwnedStoppedObserverCannotAcknowledgeDetach(t *testing.T) {
	lock, err := os.CreateTemp(t.TempDir(), "startup-lock")
	if err != nil {
		t.Fatal(err)
	}
	defer closeOwnedFile(lock)
	process, connection, _ := ownedTestProcess(t, 9, lock)
	if err := process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	code, outcome, err := process.Finish(true)
	if err != nil {
		t.Fatal(err)
	}
	if code == 0 || (outcome != nil && outcome.Reason == "detached") {
		t.Fatalf("stopped observer falsely acknowledged detach: code=%d outcome=%v", code, outcome)
	}
	if err := connection.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	if _, err := connection.Read(one[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("unacknowledged detach left emulator alive: %v", err)
	}
}

func TestOwnedSignaledObserverCannotAcknowledgePublishedDetach(t *testing.T) {
	executable, environment := ownedTestEnvironment(t)
	environment = append(environment, "DEVLEASE_TEST_KILLED_DETACH=1")
	listener, socket := ownedTestListener(t)
	process, err := startStartupOwned([]string{executable, "__owned_fixture", "wait", socket}, 15,
		time.Now().Add(5*time.Second), environment, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ownedTestFinish(t, process) })
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	// The fixture exits on socket EOF even if a regression preserves it.
	connection, _ := ownedTestReady(t, listener)
	code, outcome, err := process.Finish(true)
	if err != nil {
		t.Fatal(err)
	}
	if err := connection.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	if _, err := connection.Read(one[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("signaled observer's published detach left emulator alive: %v", err)
	}
	if code != 128+int(syscall.SIGKILL) || outcome != nil {
		t.Fatalf("signaled observer acknowledged detach: code=%d outcome=%v", code, outcome)
	}
	if records := ownedTestGroups(t, 15); len(records) != 0 {
		t.Fatalf("cleanup left ownership records: %v", records)
	}
}

func TestOwnedMalformedPublicationWaitIsBounded(t *testing.T) {
	ownedTestEnvironment(t)
	record := filepath.Join(stateDir(), "process-10-unpublished.json")
	if err := os.WriteFile(record, []byte("{}"), 0o600); err != nil {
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
	started := time.Now()
	err = stopOwned(10, time.Now().Add(60*time.Millisecond))
	if err == nil || !strings.Contains(err.Error(), "has not stopped") {
		t.Fatalf("busy unpublished ownership was forgotten: %v", err)
	}
	if time.Since(started) > time.Second {
		t.Fatal("unpublished ownership wait exceeded its budget")
	}
	if _, err := os.Stat(record); err != nil {
		t.Fatalf("failed cleanup lost ownership record: %v", err)
	}
	closeOwnedFile(token)
	if err := stopOwned(10, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
}

func TestOwnedMismatchedLeaderIdentityNeverAuthorizesSignal(t *testing.T) {
	process, connection, _ := ownedTestProcess(t, 11, nil)
	payload, err := json.Marshal(ownedRecord{PGID: process.process.Pid, Identity: "not-the-original-leader"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(process.record, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := stopOwned(11, time.Now().Add(time.Second)); err == nil {
		t.Fatal("a reused leader identity authorized killing the new group")
	}
	select {
	case <-process.Done():
		t.Fatal("identity mismatch signaled an unconfirmed process")
	default:
	}
	if _, err := connection.Write([]byte("still alive")); err != nil {
		t.Fatalf("unconfirmed command was stopped: %v", err)
	}
}

func TestOwnedSpawnFailureReportsTypedStartupOutcome(t *testing.T) {
	_, environment := ownedTestEnvironment(t)
	process, err := startOwned([]string{filepath.Join(t.TempDir(), "missing-command")}, 12,
		time.Now().Add(time.Second), environment, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ownedTestFinish(t, process) })
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-process.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("spawn failure did not notify the owner")
	}
	code, outcome, err := process.Finish(false)
	if err != nil || code != 127 || outcome == nil || outcome.Reason != "startup-error" || outcome.StartedAt != nil {
		t.Fatalf("spawn failure: code=%d outcome=%v error=%v", code, outcome, err)
	}
}

func TestOwnedStartupWithoutLockStillDetaches(t *testing.T) {
	executable, environment := ownedTestEnvironment(t)
	listener, socket := ownedTestListener(t)
	process, err := startStartupOwned([]string{executable, "__owned_fixture", "wait", socket}, 13,
		time.Now().Add(5*time.Second), environment, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ownedTestFinish(t, process) })
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	connection, pid := ownedTestReady(t, listener)
	t.Cleanup(func() {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("kill detached fixture: %v", err)
		}
	})
	code, outcome, err := process.Finish(true)
	if err != nil || code != 0 || outcome == nil || outcome.Reason != "detached" {
		t.Fatalf("lock-free startup detach: code=%d outcome=%v error=%v", code, outcome, err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("lock-free startup detach killed the emulator: %v", err)
	}
	ownedTestClose(connection)
}

func TestOwnedDetachReleasesStartupLockButPreservesCommand(t *testing.T) {
	lock, err := os.CreateTemp(t.TempDir(), "startup-lock")
	if err != nil {
		t.Fatal(err)
	}
	defer closeOwnedFile(lock)
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	process, connection, pid := ownedTestProcess(t, 6, lock)
	t.Cleanup(func() {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("kill detached fixture: %v", err)
		}
	})
	// The observer is now the sole keeper of the original lock description.
	closeOwnedFile(lock)
	contender, err := os.OpenFile(lock.Name(), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer closeOwnedFile(contender)
	if err := unix.Flock(int(contender.Fd()), unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("startup observer failed to inherit device lock: %v", err)
	}
	code, outcome, err := process.Finish(true)
	if err != nil || code != 0 || outcome == nil || outcome.Reason != "detached" {
		t.Fatalf("detach: code=%d outcome=%v error=%v", code, outcome, err)
	}
	if err := unix.Flock(int(contender.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatalf("detached emulator retained startup lock: %v", err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("detach stopped the emulator: %v", err)
	}
	if records := ownedTestGroups(t, 6); len(records) != 0 {
		t.Fatalf("detach left owned-work records: %v", records)
	}
	ownedTestClose(connection)
}
