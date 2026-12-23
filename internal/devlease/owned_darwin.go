//go:build darwin

package devlease

/*
#include <sys/types.h>
#include <sys/sysctl.h>
#include <sys/proc.h>
#include <errno.h>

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

// waitOwnedExit reports a clean zero exit without reaping the group leader.
func waitOwnedExit(pid int) (bool, error) {
	// kqueue filters out Darwin's spurious stopped-child waitid reports. The
	// final waitid observes status with WNOWAIT, keeping the group ID pinned.
	queue, err := unix.Kqueue()
	if err != nil {
		return false, err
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
			exited, success, waitErr := observeOwnedExit(pid, true)
			if waitErr != nil {
				return false, waitErr
			}
			if exited {
				return success, nil
			}
		}
		return false, err
	}
	var events [1]unix.Kevent_t
	for {
		n, err := unix.Kevent(queue, nil, events[:], nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return false, err
		}
		if n == 0 {
			continue
		}
		if events[0].Flags&unix.EV_ERROR != 0 && events[0].Data != 0 {
			return false, syscall.Errno(events[0].Data)
		}
		if events[0].Fflags&unix.NOTE_EXIT != 0 {
			break
		}
	}
	_, success, err := observeOwnedExit(pid, false)
	return success, err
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
