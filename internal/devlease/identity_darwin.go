package devlease

import (
	"time"

	"golang.org/x/sys/unix"
)

const monotonicClock = unix.CLOCK_UPTIME_RAW

// processIdentityStatus compares Darwin's immutable kernel start time with the
// Python-compatible registry label. Missing kernel facts are not proof of death.
func processIdentityStatus(pid int, expected string, timeout time.Duration) string {
	_, start, zombie, ok := processInfo(pid, timeout)
	if !ok || expected == "" {
		return "unknown"
	}
	if zombie || start != expected {
		return "dead"
	}
	return "alive"
}

func processInfo(pid int, _ time.Duration) (int, string, bool, bool) {
	p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || p == nil || int(p.Proc.P_pid) != pid || p.Proc.P_starttime.Sec <= 0 {
		return 0, "", false, false
	}
	// The Python registry normalized ps lstart in the C locale and UTC.
	return int(p.Eproc.Ppid), time.Unix(p.Proc.P_starttime.Sec, 0).UTC().Format("Mon Jan 2 15:04:05 2006"), p.Proc.P_stat == 5, true
}
