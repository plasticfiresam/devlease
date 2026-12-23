package devlease

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// supervise is entered only in a new session with private inherited descriptors.
// The observer remains an unreaped numeric group anchor until its owner finishes.
func supervise(args []string) int {
	if len(args) == 2 && args[0] == "__wait-token" {
		return superviseTokenWait(args[1])
	}
	if unix.Getpgrp() != os.Getpid() || len(args) < 4 {
		return 2
	}
	label, lockMode, commandArgs := args[1], args[2], args[3:]
	nanos, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil || (label != "command" && label != "startup") || (lockMode != "none" && lockMode != "lock") {
		return 2
	}
	owner := os.NewFile(3, "owned-owner")
	token := os.NewFile(4, "owned-token")
	result := os.NewFile(5, "owned-result")
	defer closeOwnedFile(owner)
	defer closeOwnedFile(token)
	defer closeOwnedFile(result)
	// ExtraFiles arrive without CLOEXEC. Only the private lifetime token may
	// survive the next exec: not the owner pipe, result pipe, or startup lock.
	for _, fd := range []int{3, 4, 5} {
		unix.CloseOnExec(fd)
	}
	if lockMode == "lock" {
		startupLock := os.NewFile(6, "owned-startup-lock")
		defer closeOwnedFile(startupLock)
		unix.CloseOnExec(6)
	}
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	finished := make(chan struct{})
	defer close(finished)
	messages := readOwnedMessages(owner, finished)
	timer := time.NewTimer(max(0, time.Until(time.Unix(0, nanos))))
	defer timer.Stop()
	state := ownedSupervisor{outcome: RunOutcome{Reason: "owner-disconnected", ExitCode: intPtr(125)}}
	defer state.finish(result)
	if !state.awaitLaunch(messages, signals, timer.C, time.Unix(0, nanos), label) {
		return *state.outcome.ExitCode
	}
	if !state.start(commandArgs, token) {
		return *state.outcome.ExitCode
	}
	state.observe(messages, signals, timer.C, label)
	return *state.outcome.ExitCode
}

func superviseTokenWait(path string) int {
	token, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return 1
	}
	defer closeOwnedFile(token)
	for {
		err = unix.Flock(int(token.Fd()), unix.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return 1
	}
	return 0
}

func readOwnedMessages(owner *os.File, finished <-chan struct{}) <-chan ownedMessage {
	messages := make(chan ownedMessage, 1)
	go func() {
		var one [1]byte
		for {
			_, err := io.ReadFull(owner, one[:])
			message := ownedMessage(one[0])
			if err != nil {
				message = ownedDisconnected
			}
			select {
			case messages <- message:
			case <-finished:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return messages
}

type ownedSupervisor struct {
	outcome  RunOutcome
	started  time.Time
	child    *exec.Cmd
	done     chan struct{}
	childErr error
	orphaned bool
	detached bool
}

func (s *ownedSupervisor) exit(code int, reason string) {
	s.outcome.ExitCode, s.outcome.Reason = intPtr(code), reason
}

func (s *ownedSupervisor) expire(label string) {
	s.exit(124, "expired")
	_, _ = fmt.Fprintf(os.Stderr, "devlease: %s lease ran out, stopping the command\n", label) // Best-effort diagnostic.
}

func (s *ownedSupervisor) awaitLaunch(messages <-chan ownedMessage, signals <-chan os.Signal, expired <-chan time.Time, deadline time.Time, label string) bool {
	select {
	case message := <-messages:
		if message != ownedStart {
			return false
		}
	case received := <-signals:
		s.outcome.Signal = intPtr(int(received.(syscall.Signal)))
		return false
	case <-expired:
		s.expire(label)
		return false
	}
	if !time.Now().Before(deadline) {
		s.expire(label)
		return false
	}
	return true
}

func (s *ownedSupervisor) start(args []string, token *os.File) bool {
	s.child = exec.Command(args[0], args[1:]...)
	s.child.Stdin, s.child.Stdout, s.child.Stderr = os.Stdin, os.Stdout, os.Stderr
	s.child.ExtraFiles = []*os.File{token}
	if err := s.child.Start(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "devlease: %v\n", err) // Best-effort diagnostic.
		s.child = nil
		s.exit(127, "startup-error")
		return false
	}
	s.started = time.Now()
	startedAt := float64(s.started.UnixNano()) / 1e9
	s.outcome.StartedAt = &startedAt
	s.done = make(chan struct{})
	go func() {
		s.childErr = s.child.Wait()
		close(s.done)
	}()
	return true
}

func (s *ownedSupervisor) observe(messages <-chan ownedMessage, signals <-chan os.Signal, expired <-chan time.Time, label string) {
	select {
	case received := <-signals:
		number := int(received.(syscall.Signal))
		s.exit(128+number, "interrupted")
		s.outcome.Signal = intPtr(number)
	case message := <-messages:
		s.detached = message == ownedDetach && label == "startup"
		s.orphaned = message == ownedDisconnected
		if !s.detached {
			s.exit(125, "owner-disconnected")
			return
		}
		// If both channels were ready, the child's exit wins the handoff.
		select {
		case <-s.done:
			s.detached = false
			s.recordChildExit()
		default:
			s.exit(0, "detached")
		}
	case <-s.done:
		s.recordChildExit()
	case <-expired:
		s.expire(label)
	}
}

// recordChildExit reads ProcessState only after the wait goroutine closes done.
func (s *ownedSupervisor) recordChildExit() {
	s.exit(ownedExitCode(s.child.ProcessState), "command-exited")
	var exitError *exec.ExitError
	if errors.As(s.childErr, &exitError) {
		if status, ok := exitError.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			s.outcome.Reason = "command-signaled"
			s.outcome.Signal = intPtr(int(status.Signal()))
		}
	}
}

// finish publishes the result before any self-directed group signal. EOF from
// the owner requires a final group kill here because no owner can finish later.
func (s *ownedSupervisor) finish(result *os.File) {
	if !s.started.IsZero() {
		runtime := time.Since(s.started).Seconds()
		s.outcome.RuntimeSeconds = &runtime
	}
	if err := json.NewEncoder(result).Encode(s.outcome); err != nil {
		// An unacknowledged detach must not preserve a live command.
		s.detached = false
	}
	closeOwnedFile(result)
	if s.child == nil || s.detached {
		return
	}
	stopSignal := syscall.SIGTERM
	if s.outcome.Signal != nil && s.outcome.Reason == "interrupted" {
		stopSignal = syscall.Signal(*s.outcome.Signal)
	}
	// The owner still pins and ultimately kills the group even if forwarding
	// fails here. An orphan has no owner and must use its own final kill below.
	_ = unix.Kill(-unix.Getpgrp(), stopSignal)
	grace := time.NewTimer(500 * time.Millisecond)
	select {
	case <-s.done:
	case <-grace.C:
	}
	grace.Stop()
	if s.orphaned {
		_ = unix.Kill(-unix.Getpgrp(), syscall.SIGKILL) // Best effort; success kills this observer too.
	}
}
