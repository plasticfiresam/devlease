//go:build linux

package main

import (
	"errors"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

func waitOwnedExit(pid int) error {
	for {
		var information unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &information, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func ownedIdentity(pid int) (string, error) {
	info, err := readLinuxProcessStat(pid, os.ReadFile)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strconv.FormatUint(info.startTicks, 10), nil
}
