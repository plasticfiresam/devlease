//go:build linux

package devlease

import (
	"errors"
	"os"
	"strconv"
	"syscall"
)

// waitOwnedExit reports a clean zero exit without reaping the group leader.
func waitOwnedExit(pid int) (bool, error) {
	_, success, err := observeOwnedExit(pid, false)
	return success, err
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
