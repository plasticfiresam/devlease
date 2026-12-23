package devlease

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const ownedFinishBudget = 2 * time.Second

type ownedMessage byte

const (
	ownedDisconnected ownedMessage = 0
	ownedStart        ownedMessage = 'S'
	ownedDetach       ownedMessage = 'D'
)

// RunOutcome is the observer's command result. Nil numeric fields mean that no
// value was observed (for example, a command that never started has no runtime).
type RunOutcome struct {
	Reason         string   `json:"reason"`
	ExitCode       *int     `json:"exit_code"`
	Signal         *int     `json:"signal"`
	StartedAt      *float64 `json:"started_at"`
	RuntimeSeconds *float64 `json:"runtime_seconds"`
}

func intPtr(v int) *int { return &v }

// closeOwnedFile releases private pipes, read descriptors, or lifetime tokens.
// Close errors cannot be retried safely and do not change the cleanup decision.
func closeOwnedFile(file *os.File) {
	if file != nil {
		_ = file.Close() // Best effort: closing releases the descriptor and flock.
	}
}

type ownedRecord struct {
	PGID     int    `json:"pgid"`
	Identity string `json:"identity,omitempty"`
}

type ownedProcess struct {
	process     *os.Process
	pipe        *os.File
	result      *os.File
	record      string
	startup     bool
	started     bool
	done        chan struct{}
	doneErr     error
	doneSuccess bool

	mu       sync.Mutex
	finished bool
	code     int
	outcome  *RunOutcome
}

// ownedGroups treats DEVLEASE_DIR literally, including glob metacharacters.
// A registry that has not been created is empty; other read errors must prevent
// callers from treating unreadable ownership as a free device.
func ownedGroups(id int) ([]string, error) {
	directory := stateDir()
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read owned process directory: %w", err)
	}
	prefix := fmt.Sprintf("process-%d-", id)
	var records []string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".json") {
			continue
		}
		records = append(records, stateFile(name))
	}
	return records, nil
}

func ownedTokenPath(record string) string {
	return strings.TrimSuffix(record, ".json") + ".lock"
}

func forgetOwned(record string) error {
	// Remove the token first so failure cannot discard the published group.
	// Callers hold the device lock and have already proved cleanup is safe.
	for _, path := range []string{ownedTokenPath(record), record} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func readOwnedRecord(path string) (ownedRecord, error) {
	var record ownedRecord
	data, err := os.ReadFile(path)
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return record, err
	}
	if record.PGID <= 1 || record.PGID == unix.Getpgrp() {
		return record, errors.New("invalid owned process group")
	}
	return record, nil
}

func ownedGroupExists(pgid int) (bool, error) {
	err := unix.Kill(-pgid, 0)
	if errors.Is(err, syscall.ESRCH) {
		return false, nil
	}
	if err == nil || errors.Is(err, syscall.EPERM) {
		return true, nil
	}
	return false, err
}

func tryOwnedToken(path string) (*os.File, bool, error) {
	token, err := os.OpenFile(ownedTokenPath(path), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	err = unix.Flock(int(token.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if err == nil {
		return token, false, nil
	}
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return token, true, nil
	}
	closeOwnedFile(token)
	return nil, false, err
}

// A blocking flock is not cancellable by closing its fd on Linux. Isolating the
// contended wait in a small helper makes timeout cancellation bounded without
// leaving blocked goroutines, locked file descriptions, or reused descriptors.
func waitOwnedToken(record string, deadline time.Time) error {
	token, locked, err := tryOwnedToken(record)
	if err != nil {
		return err
	}
	closeOwnedFile(token)
	if !locked {
		return nil
	}
	if time.Until(deadline) <= 0 {
		return errors.New("owned process group has not stopped; retry release")
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	command := exec.Command(executable, "__supervise", "__wait-token", ownedTokenPath(record))
	if err := command.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	timer := time.NewTimer(max(0, time.Until(deadline)))
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		killErr := command.Process.Kill()
		waitErr := <-done
		if killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
			return errors.Join(errors.New("stop owned token waiter"), killErr, waitErr)
		}
		return errors.New("owned process group has not stopped; retry release")
	}
}

// ownedBusy requires the device lock because it may prune stale publications.
// Unreadable state never proves that the device is available for reuse.
func ownedBusy(id int) (bool, error) {
	records, err := ownedGroups(id)
	if err != nil {
		return false, err
	}
	for _, path := range records {
		if busy, err := ownedRecordBusy(path); err != nil || busy {
			return busy, err
		}
	}
	return false, nil
}

func ownedRecordBusy(path string) (bool, error) {
	token, locked, err := tryOwnedToken(path)
	if err != nil {
		return false, err
	}
	defer closeOwnedFile(token)
	if locked {
		return true, nil
	}
	record, readErr := readOwnedRecord(path)
	if readErr == nil {
		exists, err := ownedGroupExists(record.PGID)
		if err != nil || exists {
			return exists, err
		}
	}
	return false, forgetOwned(path)
}

// stopOwned requires the device lock. Records survive any failed cleanup so
// another owner cannot reuse the device before the inherited token is free.
func stopOwned(id int, deadline time.Time) error {
	records, err := ownedGroups(id)
	if err != nil {
		return err
	}
	for _, path := range records {
		if err := stopOwnedRecord(path, deadline); err != nil {
			return err
		}
	}
	return nil
}

func stopOwnedRecord(path string, deadline time.Time) error {
	token, locked, err := tryOwnedToken(path)
	if err != nil {
		return err
	}
	defer closeOwnedFile(token)
	record, readErr := readOwnedRecord(path)
	if readErr != nil {
		if locked {
			if err := waitOwnedToken(path, deadline); err != nil {
				return err
			}
		}
		return forgetOwned(path)
	}
	if locked {
		if err := killOwnedRecord(record); err != nil {
			return err
		}
		if err := waitOwnedToken(path, deadline); err != nil {
			return err
		}
	} else {
		exists, err := ownedGroupExists(record.PGID)
		if err != nil {
			return err
		}
		if exists {
			return errors.New("owned process token is unavailable but its group still exists; confirm the original command has stopped before retrying release")
		}
	}
	return forgetOwned(path)
}

func killOwnedRecord(record ownedRecord) error {
	// An inherited token can outlive a descendant that changed groups.
	// A reused numeric leader is never authority to signal a new group.
	identity, err := ownedIdentity(record.PGID)
	if err != nil {
		return err
	}
	if record.Identity != "" && identity != "" && record.Identity != identity {
		return errors.New("owned process token is unavailable for the original group; confirm the original command has stopped before retrying release")
	}
	if err := unix.Kill(-record.PGID, unix.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// startOwned publishes ownership before opening the launch gate. The caller must
// hold the device lock until Start and through any subsequent Finish cleanup.
func startOwned(args []string, deviceID int, deadline time.Time, env []string, startupLock *os.File) (*ownedProcess, error) {
	return startOwnedMode(args, deviceID, deadline, env, startupLock, startupLock != nil)
}

// startStartupOwned also permits acknowledged detachment without an inherited
// startup lock; a nil lock must not turn a startup process into a command.
func startStartupOwned(args []string, deviceID int, deadline time.Time, env []string, startupLock *os.File) (*ownedProcess, error) {
	return startOwnedMode(args, deviceID, deadline, env, startupLock, true)
}

func startOwnedMode(args []string, deviceID int, deadline time.Time, env []string, startupLock *os.File, startup bool) (_ *ownedProcess, resultErr error) {
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return nil, err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	path := stateFile(fmt.Sprintf("process-%d-%s.json", deviceID, hex.EncodeToString(nonce[:])))
	token, err := os.OpenFile(ownedTokenPath(path), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	defer closeOwnedFile(token)
	// Only failures before an observer starts may unlink unconditionally.
	// Once launched, Finish alone may forget ownership after group cleanup.
	launched := false
	defer func() {
		if resultErr != nil && !launched {
			resultErr = errors.Join(resultErr, forgetOwned(path))
		}
	}()
	if err := unix.Flock(int(token.Fd()), unix.LOCK_EX); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		return nil, err
	}
	gate, owner, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer closeOwnedFile(gate)
	defer func() {
		if resultErr != nil {
			closeOwnedFile(owner)
		}
	}()
	result, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer closeOwnedFile(writer)
	defer func() {
		if resultErr != nil {
			closeOwnedFile(result)
		}
	}()
	command, quiet, err := ownedCommand(args, deadline, env, startup, startupLock, gate, token, writer)
	if err != nil {
		return nil, err
	}
	defer closeOwnedFile(quiet)
	if err := command.Start(); err != nil {
		return nil, err
	}
	launched = true
	process := &ownedProcess{
		process: command.Process, pipe: owner, result: result, record: path,
		startup: startup, done: make(chan struct{}),
	}
	go func() {
		process.doneSuccess, process.doneErr = waitOwnedExit(command.Process.Pid)
		close(process.done)
	}()
	if err := publishOwned(path, command.Process.Pid); err != nil {
		// Drop private inherited ends before waiting for lifetime-token EOF.
		closeOwnedFile(token)
		closeOwnedFile(writer)
		_, _, cleanupErr := process.Finish(false)
		return nil, errors.Join(err, cleanupErr)
	}
	return process, nil
}

func ownedCommand(args []string, deadline time.Time, env []string, startup bool, startupLock, gate, token, writer *os.File) (*exec.Cmd, *os.File, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	label := "command"
	if startup {
		label = "startup"
	}
	lockMode := "none"
	if startupLock != nil {
		lockMode = "lock"
	}
	// Forward raw argv after the fixed supervisor fields. JSON would replace
	// non-UTF-8 filename bytes and pack all arguments into one OS argument.
	command := exec.Command(executable, "__supervise", strconv.FormatInt(deadline.UnixNano(), 10), label, lockMode)
	command.Args = append(command.Args, args...)
	command.Env = env
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	command.ExtraFiles = []*os.File{gate, token, writer}
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if startupLock != nil {
		command.ExtraFiles = append(command.ExtraFiles, startupLock)
	}
	var quiet *os.File
	if startup {
		quiet, err = os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		if err != nil {
			return nil, nil, err
		}
		command.Stdout, command.Stderr = quiet, quiet
	}
	return command, quiet, nil
}

func publishOwned(path string, pid int) error {
	identity, err := ownedIdentity(pid)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(ownedRecord{PGID: pid, Identity: identity})
	if err != nil {
		return err
	}
	return os.WriteFile(path, payload, 0o600)
}

// Start opens the launch gate exactly once after ownership is published.
// The caller must hold the device lock; concurrent process methods are serialized.
func (p *ownedProcess) Start() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finished || p.started {
		return errors.New("owned process launch gate is already closed")
	}
	if _, err := p.pipe.Write([]byte{byte(ownedStart)}); err != nil {
		return err
	}
	p.started = true
	return nil
}

// Done observes exit without reaping: the numeric group leader remains pinned
// until the device-locked caller has sent its final group signal in Finish.
func (p *ownedProcess) Done() <-chan struct{} { return p.done }

// Signal forwards a signal to the unreaped observer, which handles command-group
// forwarding. After successful Finish it refuses to address the now-reusable PID.
func (p *ownedProcess) Signal(sig syscall.Signal) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finished {
		return os.ErrProcessDone
	}
	return unix.Kill(p.process.Pid, sig)
}

// readOutcome is best effort: a killed observer may publish no result at all.
// Invalid or incomplete results never acknowledge a startup detach.
func (p *ownedProcess) readOutcome() {
	if p.result == nil {
		return
	}
	result := p.result
	p.result = nil
	defer closeOwnedFile(result)
	// Descendants do not inherit this descriptor. Bound a crashed observer's
	// result read independently of its command's inherited lifetime token.
	if err := result.SetReadDeadline(time.Now().Add(ownedFinishBudget)); err != nil {
		return
	}
	var outcome RunOutcome
	if err := json.NewDecoder(result).Decode(&outcome); err == nil {
		p.outcome = &outcome
	}
}

// Finish must run under the device lock. Only an acknowledged startup detach
// followed by a successful observer exit preserves the command. Otherwise it
// kills the group and waits for the lifetime token.
// Failed cleanup retains the ownership record and unreaped group leader for a
// safe retry; success forgets the record before reaping the numeric PGID anchor.
// A nil outcome means the observer could not publish a result. Success is
// idempotent and subsequent calls return the original result.
func (p *ownedProcess) Finish(preserve bool) (int, *RunOutcome, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finished {
		return p.code, p.outcome, nil
	}
	preserve = preserve && p.startup && p.started && p.detachOwned()
	closeOwnedFile(p.pipe)
	if !preserve {
		if err := p.stopGroup(); err != nil {
			return 0, p.outcome, err
		}
	}
	timer := time.NewTimer(ownedFinishBudget)
	defer timer.Stop()
	select {
	case <-p.done:
	case <-timer.C:
		return 0, p.outcome, errors.New("owned supervisor has not exited; retry release")
	}
	if p.doneErr != nil {
		return 0, p.outcome, p.doneErr
	}
	// Unlink while the unreaped leader still pins its numeric group identity.
	if err := forgetOwned(p.record); err != nil {
		return 0, p.outcome, err
	}
	status, err := p.process.Wait()
	if err != nil {
		return 0, p.outcome, err
	}
	p.code = ownedExitCode(status)
	p.readOutcome()
	if !preserve && p.outcome != nil && p.outcome.Reason == "detached" {
		// An acknowledgement arriving after the timeout cannot undo stopGroup.
		p.outcome = nil
	}
	p.finished = true
	return p.code, p.outcome, nil
}

func (p *ownedProcess) detachOwned() bool {
	if _, err := p.pipe.Write([]byte{byte(ownedDetach)}); err != nil {
		return false
	}
	closeOwnedFile(p.pipe)
	timer := time.NewTimer(ownedFinishBudget)
	defer timer.Stop()
	select {
	case <-p.done:
		p.readOutcome()
		return p.doneErr == nil && p.doneSuccess && p.outcome != nil && p.outcome.Reason == "detached" &&
			p.outcome.ExitCode != nil && *p.outcome.ExitCode == 0
	case <-timer.C:
		return false
	}
}

func (p *ownedProcess) stopGroup() error {
	err := unix.Kill(-p.process.Pid, unix.SIGKILL)
	if err != nil && !errors.Is(err, syscall.ESRCH) {
		// Darwin can report EPERM for an all-zombie process group. Only our
		// observed, unreaped leader and a free token justify ignoring it.
		if !errors.Is(err, syscall.EPERM) {
			return err
		}
		select {
		case <-p.done:
		default:
			return err
		}
		token, locked, tokenErr := tryOwnedToken(p.record)
		if tokenErr != nil {
			return tokenErr
		}
		closeOwnedFile(token)
		if locked || p.doneErr != nil {
			return err
		}
	}
	return waitOwnedToken(p.record, time.Now().Add(ownedFinishBudget))
}

func ownedExitCode(status *os.ProcessState) int {
	if wait, ok := status.Sys().(syscall.WaitStatus); ok && wait.Signaled() {
		return 128 + int(wait.Signal())
	}
	return status.ExitCode()
}
