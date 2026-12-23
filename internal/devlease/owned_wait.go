//go:build darwin || linux

package devlease

/*
#include <sys/types.h>
#include <sys/wait.h>
#include <signal.h>
#include <errno.h>

// siginfo_t has platform-specific layout. Read its named fields through libc.
static int devlease_waitid(int pid, int nonblock, int *exited, int *success) {
    siginfo_t info = {0};
    int options = WEXITED | WNOWAIT | (nonblock ? WNOHANG : 0);
    if (waitid(P_PID, (id_t)pid, &info, options) < 0) return errno;
    *exited = info.si_pid == pid &&
        (info.si_code == CLD_EXITED || info.si_code == CLD_KILLED || info.si_code == CLD_DUMPED);
    *success = *exited && info.si_code == CLD_EXITED && info.si_status == 0;
    return 0;
}
*/
import "C"

import (
	"errors"
	"syscall"
)

// observeOwnedExit leaves the leader unreaped: its PGID must stay pinned
// until the owner decides whether to preserve or stop the command group.
func observeOwnedExit(pid int, nonblock bool) (exited, success bool, err error) {
	var done, clean, mode C.int
	if nonblock {
		mode = 1
	}
	for {
		code := C.devlease_waitid(C.int(pid), mode, &done, &clean)
		if code == 0 {
			if !nonblock && done == 0 {
				return false, false, errors.New("owned observer exit notification had no exit status")
			}
			return done != 0, clean != 0, nil
		}
		if syscall.Errno(code) != syscall.EINTR {
			return false, false, syscall.Errno(code)
		}
	}
}
