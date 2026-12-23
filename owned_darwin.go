//go:build darwin

package main

/*
#include <sys/types.h>
#include <sys/sysctl.h>
#include <sys/proc.h>
#include <sys/wait.h>
#include <signal.h>
#include <errno.h>

static int devlease_waitid(int pid, int nonblock, int *exited) {
    siginfo_t info = {0};
    int options = WEXITED | WNOWAIT | (nonblock ? WNOHANG : 0);
    if (waitid(P_PID, (id_t)pid, &info, options) < 0) return errno;
    *exited = info.si_pid == pid &&
        (info.si_code == CLD_EXITED || info.si_code == CLD_KILLED || info.si_code == CLD_DUMPED);
    return 0;
}

static int devlease_process_identity(int pid, long long *sec, long long *usec) {
    int mib[] = {CTL_KERN, KERN_PROC, KERN_PROC_PID, pid};
    struct kinfo_proc info;
    size_t size = sizeof(info);
    if (sysctl(mib, 4, &info, &size, NULL, 0) < 0) return errno;
    if (!size) return ESRCH;
    *sec = info.kp_proc.p_starttime.tv_sec;
    *usec = info.kp_proc.p_starttime.tv_usec;
    return 0;
}
*/
import "C"

import (
	"errors"
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

func darwinOwnedExit(pid int, nonblock bool) (bool, error) {
	var exited C.int
	var mode C.int
	if nonblock {
		mode = 1
	}
	for {
		code := C.devlease_waitid(C.int(pid), mode, &exited)
		if code == 0 {
			return exited != 0, nil
		}
		if syscall.Errno(code) != syscall.EINTR {
			return false, syscall.Errno(code)
		}
	}
}

func waitOwnedExit(pid int) error {
	// kqueue filters out Darwin's spurious stopped-child waitid reports. The
	// final waitid observes status with WNOWAIT, keeping the group ID pinned.
	queue, err := unix.Kqueue()
	if err != nil {
		return err
	}
	defer func() {
		_ = unix.Close(queue) // Best effort: this private kqueue has no recoverable writes.
	}()
	changes := []unix.Kevent_t{{
		Ident: uint64(pid), Filter: unix.EVFILT_PROC,
		Flags: unix.EV_ADD | unix.EV_ONESHOT, Fflags: unix.NOTE_EXIT,
	}}
	_, err = unix.Kevent(queue, changes, nil, nil)
	if err != nil {
		if errors.Is(err, syscall.ESRCH) {
			exited, waitErr := darwinOwnedExit(pid, true)
			if waitErr != nil {
				return waitErr
			}
			if exited {
				return nil
			}
		}
		return err
	}
	var events [1]unix.Kevent_t
	for {
		n, err := unix.Kevent(queue, nil, events[:], nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		if events[0].Flags&unix.EV_ERROR != 0 && events[0].Data != 0 {
			return syscall.Errno(events[0].Data)
		}
		if events[0].Fflags&unix.NOTE_EXIT != 0 {
			break
		}
	}
	exited, err := darwinOwnedExit(pid, false)
	if err != nil {
		return err
	}
	if !exited {
		return errors.New("owned observer exit notification had no exit status")
	}
	return nil
}

func ownedIdentity(pid int) (string, error) {
	var seconds, micros C.longlong
	code := C.devlease_process_identity(C.int(pid), &seconds, &micros)
	if code == C.ESRCH {
		return "", nil
	}
	if code != 0 {
		return "", syscall.Errno(code)
	}
	return fmt.Sprintf("%d:%d", int64(seconds), int64(micros)), nil
}
