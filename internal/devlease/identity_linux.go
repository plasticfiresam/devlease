package devlease

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const monotonicClock = unix.CLOCK_MONOTONIC

// linuxProcessStat contains only the proc fields needed for identity and liveness.
// startTicks is boot-relative and does not change when the wall clock is adjusted.
type linuxProcessStat struct {
	parent     int
	startTicks uint64
	zombie     bool
}

// parseLinuxProcessStat handles comm containing spaces and closing parentheses.
// Linux reports starttime (field 22) in USER_HZ, 100 on supported architectures.
func parseLinuxProcessStat(pid int, data []byte) (linuxProcessStat, error) {
	text := string(data)
	open, end := strings.IndexByte(text, '('), strings.LastIndexByte(text, ')')
	if open < 1 || end <= open {
		return linuxProcessStat{}, fmt.Errorf("invalid process stat for %d", pid)
	}
	found, err := strconv.Atoi(strings.TrimSpace(text[:open]))
	if err != nil || found != pid {
		return linuxProcessStat{}, fmt.Errorf("invalid process stat PID for %d", pid)
	}
	fields := strings.Fields(text[end+1:])
	if len(fields) < 20 || len(fields[0]) != 1 || !strings.ContainsRune("RSDZTtXxKWPI", rune(fields[0][0])) {
		return linuxProcessStat{}, fmt.Errorf("invalid process stat fields for %d", pid)
	}
	parent, err := strconv.Atoi(fields[1])
	if err != nil || parent < 0 {
		return linuxProcessStat{}, fmt.Errorf("invalid process parent for %d", pid)
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return linuxProcessStat{}, fmt.Errorf("invalid process start ticks for %d: %w", pid, err)
	}
	return linuxProcessStat{parent: parent, startTicks: ticks, zombie: fields[0] == "Z"}, nil
}

func readLinuxProcessStat(pid int, readFile func(string) ([]byte, error)) (linuxProcessStat, error) {
	data, err := readFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return linuxProcessStat{}, err
	}
	return parseLinuxProcessStat(pid, data)
}

// linuxProcessStart reads btime anew: the kernel adjusts it with the wall clock.
// The result retains the Python registry's normalized C-locale UTC representation.
func linuxProcessStart(info linuxProcessStat, readFile func(string) ([]byte, error)) (string, error) {
	data, err := readFile("/proc/stat")
	if err != nil {
		return "", err
	}
	for line := range bytes.Lines(data) {
		value, ok := bytes.CutPrefix(line, []byte("btime "))
		if !ok {
			continue
		}
		boot, err := strconv.ParseInt(string(bytes.TrimSpace(value)), 10, 64)
		if err != nil || boot <= 0 {
			return "", fmt.Errorf("invalid Linux boot time %q", value)
		}
		seconds := info.startTicks / 100
		if seconds > uint64((1<<63-1)-boot) {
			return "", fmt.Errorf("process start time overflows Unix seconds")
		}
		return time.Unix(boot+int64(seconds), 0).UTC().Format("Mon Jan 2 15:04:05 2006"), nil
	}
	return "", fmt.Errorf("boot time unavailable in /proc/stat")
}

type linuxIdentityObservation struct {
	pid       int
	start     string
	ticks     uint64
	ambiguous bool
}

// linuxIdentityCache binds previously observed UTC labels to immutable ticks.
// Its fixed capacity bounds memory in a long-running serve process; eviction
// loses proof, never turns an uncertain observation into proof of death.
type linuxIdentityCache struct {
	mu      sync.Mutex
	entries [256]linuxIdentityObservation
	next    int
}

var linuxIdentities linuxIdentityCache

func (c *linuxIdentityCache) remember(pid int, start string, ticks uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for index := range c.entries {
		entry := &c.entries[index]
		if entry.pid == pid && entry.start == start {
			// A repeated UTC label can collide after clock corrections.
			// Never bind that ambiguous label to just one of its processes.
			if entry.ticks != ticks {
				entry.ambiguous = true
			}
			return
		}
	}
	c.entries[c.next] = linuxIdentityObservation{pid: pid, start: start, ticks: ticks}
	c.next = (c.next + 1) % len(c.entries)
}

func (c *linuxIdentityCache) status(pid int, start string, ticks uint64) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, entry := range c.entries {
		if entry.pid == pid && entry.start == start {
			if entry.ambiguous {
				return "unknown"
			}
			if entry.ticks == ticks {
				return "alive"
			}
			return "dead"
		}
	}
	return "unknown"
}

func linuxProcessInfo(pid int, readFile func(string) ([]byte, error)) (int, string, bool, bool) {
	info, err := readLinuxProcessStat(pid, readFile)
	if err != nil {
		return 0, "", false, false
	}
	start, err := linuxProcessStart(info, readFile)
	if err != nil {
		return 0, "", info.zombie, false
	}
	linuxIdentities.remember(pid, start, info.startTicks)
	return info.parent, start, info.zombie, true
}

func processInfo(pid int, _ time.Duration) (int, string, bool, bool) {
	return linuxProcessInfo(pid, os.ReadFile)
}

func linuxIdentityStatus(pid int, expected string, readFile func(string) ([]byte, error), observations *linuxIdentityCache) string {
	info, err := readLinuxProcessStat(pid, readFile)
	if err != nil || expected == "" {
		return "unknown"
	}
	if info.zombie {
		return "dead"
	}
	known := observations.status(pid, expected, info.startTicks)
	if known == "alive" {
		return known
	}
	start, err := linuxProcessStart(info, readFile)
	if err != nil {
		return "unknown"
	}
	if start == expected {
		// A new owner may share an older process's second-resolution label.
		// Do not reject it solely because this observer remembers older ticks.
		observations.remember(pid, start, info.startTicks)
		return "alive"
	}
	if known == "dead" {
		return known
	}
	// A different UTC label may mean either PID reuse or a wall-clock
	// adjustment. A fresh client has no evidence to distinguish them.
	return "unknown"
}

// processIdentityStatus compares registry identity without treating a changed
// wall-clock offset as proof of PID reuse. Missing proc facts remain unknown;
// the caller may independently prove absence with kill(pid, 0).
func processIdentityStatus(pid int, expected string, _ time.Duration) string {
	return linuxIdentityStatus(pid, expected, os.ReadFile, &linuxIdentities)
}
