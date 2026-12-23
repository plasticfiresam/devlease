//go:build linux

package devlease

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

func linuxStatFixture(pid, parent int, state, ticks string) []byte {
	return []byte(fmt.Sprintf("%d (command with ) parentheses) %s %d 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 %s 0", pid, state, parent, ticks))
}

func linuxIdentityFiles(stat []byte, boot string) func(string) ([]byte, error) {
	return func(path string) ([]byte, error) {
		if path == "/proc/stat" {
			return []byte("cpu 1 2 3\nbtime " + boot + "\n"), nil
		}
		return stat, nil
	}
}

func TestLinuxProcessInfoUsesCurrentBootTimeAndPythonUTC(t *testing.T) {
	stat := linuxStatFixture(42, 7, "S", "12345")
	parent, start, zombie, ok := linuxProcessInfo(42, linuxIdentityFiles(stat, "1704067200"))
	if !ok || parent != 7 || zombie || start != "Mon Jan 1 00:02:03 2024" {
		t.Fatalf("initial process identity: parent=%d start=%q zombie=%v ok=%v", parent, start, zombie, ok)
	}
	_, corrected, _, ok := linuxProcessInfo(42, linuxIdentityFiles(stat, "1704070800"))
	if !ok || corrected != "Mon Jan 1 01:02:03 2024" {
		t.Fatalf("clock correction retained stale btime: start=%q ok=%v", corrected, ok)
	}
}

func TestLinuxIdentitySurvivesClockCorrectionAndDetectsObservedPIDReuse(t *testing.T) {
	var observations linuxIdentityCache
	stat := linuxStatFixture(42, 7, "S", "12345")
	read := linuxIdentityFiles(stat, "1704067200")
	info, err := readLinuxProcessStat(42, read)
	if err != nil {
		t.Fatal(err)
	}
	observations.remember(42, "Mon Jan 1 00:02:03 2024", info.startTicks)
	corrected := linuxIdentityFiles(stat, "1704070800")
	if got := linuxIdentityStatus(42, "Mon Jan 1 00:02:03 2024", corrected, &observations); got != "alive" {
		t.Fatalf("same monotonic process after clock correction: %s", got)
	}
	// A new client has no evidence binding an old wall-clock label to ticks.
	var freshClient linuxIdentityCache
	if got := linuxIdentityStatus(42, "Mon Jan 1 00:02:03 2024", corrected, &freshClient); got != "unknown" {
		t.Fatalf("new client claimed death from an ambiguous wall-clock mismatch: %s", got)
	}
	reused := linuxIdentityFiles(linuxStatFixture(42, 7, "S", "22345"), "1704070800")
	if got := linuxIdentityStatus(42, "Mon Jan 1 00:02:03 2024", reused, &observations); got != "dead" {
		t.Fatalf("observed monotonic identity change was not detected: %s", got)
	}
}

func TestLinuxIdentityCacheEvictionAndCollisionsAreConservative(t *testing.T) {
	var observations linuxIdentityCache
	expected := "Mon Jan 1 00:02:03 2024"
	observations.remember(42, expected, 12345)
	for pid := 1000; pid < 1300; pid++ {
		observations.remember(pid, expected, 12345)
	}
	read := linuxIdentityFiles(linuxStatFixture(42, 7, "S", "12345"), "1704070800")
	if got := linuxIdentityStatus(42, expected, read, &observations); got != "unknown" {
		t.Fatalf("eviction fabricated evidence of death: %s", got)
	}
	observations.remember(42, expected, 12345)
	colliding := linuxIdentityFiles(linuxStatFixture(42, 7, "S", "22345"), "1704067100")
	if got := linuxIdentityStatus(42, expected, colliding, &observations); got != "alive" {
		t.Fatalf("current UTC identity rejected as an older cached process: %s", got)
	}
	observations.remember(42, expected, 22345)
	if got := linuxIdentityStatus(42, expected, read, &observations); got != "unknown" {
		t.Fatalf("colliding UTC labels fabricated proof of death: %s", got)
	}
}

func TestLinuxIdentityUnknownOnMalformedOrUnavailableFacts(t *testing.T) {
	for _, stat := range []string{"", "42 command S 7", "42 (command) S 7", string(linuxStatFixture(99, 7, "S", "123")), string(linuxStatFixture(42, 7, "S", "invalid"))} {
		var observations linuxIdentityCache
		if got := linuxIdentityStatus(42, "Mon Jan 1 00:02:03 2024", linuxIdentityFiles([]byte(stat), "1704067200"), &observations); got != "unknown" {
			t.Fatalf("malformed process facts %q: %s", stat, got)
		}
	}
	for _, readErr := range []error{os.ErrPermission, syscall.ESRCH, os.ErrNotExist} {
		var observations linuxIdentityCache
		read := func(string) ([]byte, error) { return nil, readErr }
		if got := linuxIdentityStatus(42, "old", read, &observations); got != "unknown" {
			t.Fatalf("unavailable process facts %v: %s", readErr, got)
		}
	}
	var observations linuxIdentityCache
	if got := linuxIdentityStatus(42, "old", linuxIdentityFiles(linuxStatFixture(42, 7, "Z", "12345"), "invalid"), &observations); got != "dead" {
		t.Fatalf("confirmed zombie required wall-clock evidence: %s", got)
	}
}

func TestLinuxProcParserSharedByOwnedIdentity(t *testing.T) {
	stat := linuxStatFixture(42, 7, "S", "12345")
	info, err := parseLinuxProcessStat(42, stat)
	if err != nil || info.parent != 7 || info.startTicks != 12345 || info.zombie {
		t.Fatalf("process fields: %+v error=%v", info, err)
	}
	for _, input := range []string{"42 S 7", strings.Replace(string(stat), "12345", "-1", 1)} {
		if _, err := parseLinuxProcessStat(42, []byte(input)); err == nil {
			t.Fatalf("malformed process identity accepted: %q", input)
		}
	}
}

func TestLinuxProcessIdentityStatusCurrentProcess(t *testing.T) {
	_, start, _, ok := processInfo(os.Getpid(), time.Second)
	if !ok {
		t.Fatal("current process identity unavailable")
	}
	if got := processIdentityStatus(os.Getpid(), start, time.Second); got != "alive" {
		t.Fatalf("current process liveness: %s", got)
	}
	if _, err := parseLinuxProcessStat(os.Getpid(), []byte("malformed")); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid stat must be a parse error: %v", err)
	}
}
