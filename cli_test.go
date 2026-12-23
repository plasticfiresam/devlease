package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"
)

func TestParseCLIUsesDecimalIntegerFlags(t *testing.T) {
	tests := []struct {
		name  string
		args  []string
		want  int
		value func(cliCommand) int
	}{
		{"pid", []string{"acquire", "--kind", "ios", "--ttl", "20m", "--pid", "00008"}, 8, func(c cliCommand) int { return c.reservation.pid }},
		{"limit", []string{"history", "--limit", "0010"}, 10, func(c cliCommand) int { return c.limit }},
		{"serve port", []string{"serve", "--port", "07788"}, 7788, func(c cliCommand) int { return c.port }},
		{"service port", []string{"service", "install", "--port", "07788"}, 7788, func(c cliCommand) int { return c.port }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			command, err := parseCLI(tt.args)
			if err != nil {
				t.Fatal(err)
			}
			if got := tt.value(command); got != tt.want {
				t.Fatalf("parsed integer = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestParseCLIRejectsNondecimalIntegerFlags(t *testing.T) {
	for _, args := range [][]string{
		{"acquire", "--kind", "ios", "--ttl", "20m", "--pid", "0x10"},
		{"history", "--limit", "0x10"},
		{"serve", "--port", "0x10"},
		{"service", "install", "--port", "0x10"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			if _, err := parseCLI(args); !isBad(err) {
				t.Fatalf("parse error = %v, want usage error", err)
			}
		})
	}
}

func TestZeroPortResolvesFromRegistryAndExplicitOverrideWins(t *testing.T) {
	db := historyTestDB(t)
	if err := setConfig(db, "port", "08123"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ port, want int }{{0, 8123}, {9191, 9191}} {
		got, err := configuredPort(tc.port)
		if err != nil || got != tc.want {
			t.Fatalf("port %d: got %d, %v; want %d", tc.port, got, err, tc.want)
		}
	}
}

func TestParseCLIPreservesExplicitZeroPort(t *testing.T) {
	for _, args := range [][]string{{"serve", "--port", "000"}, {"service", "install", "--port", "000"}} {
		command, err := parseCLI(args)
		if err != nil {
			t.Fatal(err)
		}
		if command.port != 0 {
			t.Fatalf("port = %d, want registry-setting sentinel 0", command.port)
		}
	}
}

func TestParseCLIPreservesOpaqueChildArguments(t *testing.T) {
	args := []string{"run", "--kind", "android", "--ttl", "30", "--", "child", "--help", "--pid", "0008"}
	command, err := parseCLI(args)
	if err != nil {
		t.Fatal(err)
	}
	if command.help != "" || strings.Join(command.pos, "|") != "child|--help|--pid|0008" {
		t.Fatalf("child arguments = %q, help = %q", command.pos, command.help)
	}
	if !command.reservation.run {
		t.Fatal("run parsed as acquisition")
	}
}

func TestCLIRejectsMissingFlagValuesBeforeOpeningRegistry(t *testing.T) {
	tests := [][]string{
		{"run", "--kind", "ios", "--ttl", "5m", "--note", "--boot", "--", "child"},
		{"run", "--kind", "ios", "--ttl", "5m", "--note", "--device=Demo phone", "--", "child"},
		{"run", "--kind", "ios", "--ttl", "5m", "--note", "--help", "--", "child"},
		{"run", "--kind", "ios", "--ttl", "5m", "--note", "--", "child"},
		{"run", "--kind", "ios", "--ttl", "5m", "--note"},
		{"acquire", "--kind", "--ttl", "5m"},
		{"acquire", "--kind", "ios", "--ttl", "5m", "--profile", "--boot"},
		{"acquire", "--kind", "ios", "--ttl", "5m", "--wait", "--boot"},
		{"request-device", "--kind", "ios", "--name", "--profile", "phone", "--os", "27", "--reason", "QA"},
		{"request-device", "--kind", "ios", "--name", "QA", "--profile", "phone", "--os", "27", "--reason", "--unknown"},
		{"renew", "8", "--ttl", "--help"},
		{"history", "--limit", "--json"},
		{"serve", "--port", "--help"},
		{"service", "install", "--port", "--help"},
	}
	for _, args := range tests {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			home := t.TempDir()
			registry := filepath.Join(home, "registry")
			t.Setenv("HOME", home)
			t.Setenv("DEVLEASE_DIR", registry)
			t.Setenv("DEVLEASE_FAKE_FILE", filepath.Join(home, "missing-fake.json"))
			if _, err := dispatch(args); !isBad(err) {
				t.Fatalf("dispatch error = %v, want usage error", err)
			}
			if _, err := os.Stat(registry); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("registry touched before argument validation: %v", err)
			}
		})
	}
}

func TestParseCLIPreservesExplicitOptionLikeValues(t *testing.T) {
	for _, note := range []string{"--boot", "--help", "--", "-1m", "", "- QA check"} {
		t.Run(note, func(t *testing.T) {
			command, err := parseCLI([]string{"run", "--kind", "ios", "--ttl", "5m", "--note=" + note, "--boot", "--", "child"})
			if err != nil {
				t.Fatal(err)
			}
			if command.reservation.note != note || !command.reservation.boot || command.help != "" {
				t.Fatalf("note = %q, boot = %v, help = %q", command.reservation.note, command.reservation.boot, command.help)
			}
		})
	}
}

func TestParseCLIRecognizesNegativeNumericValues(t *testing.T) {
	for _, note := range []string{"-1", "-0", "-1.5", "-.5", "-\u0661", "-", "", "- QA check", "-- smoke test"} {
		t.Run(note, func(t *testing.T) {
			command, err := parseCLI([]string{"run", "--kind", "ios", "--ttl", "5m", "--note", note, "--boot", "--", "child"})
			if err != nil {
				t.Fatal(err)
			}
			if command.reservation.note != note || !command.reservation.boot {
				t.Fatalf("note = %q, boot = %v", command.reservation.note, command.reservation.boot)
			}
		})
	}
	command, err := parseCLI([]string{"serve", "--port", "-1"})
	if err != nil || command.port != -1 {
		t.Fatalf("negative integer value: port = %d, error = %v", command.port, err)
	}
	for _, note := range []string{"-1m", "-1e3", "-1.", "-unknown"} {
		if _, err := parseCLI([]string{"run", "--kind", "ios", "--ttl", "5m", "--note", note, "--", "child"}); !isBad(err) {
			t.Fatalf("option-like value %q: error = %v, want usage error", note, err)
		}
	}
}

func TestParseCLIPreservesOpaqueOptionLikeChildArguments(t *testing.T) {
	for _, separator := range [][]string{nil, {"--"}} {
		args := []string{"run", "--kind", "ios", "--ttl", "5m"}
		args = append(args, separator...)
		args = append(args, "child", "--note", "--boot", "--ttl", "-5", "--help")
		command, err := parseCLI(args)
		if err != nil {
			t.Fatal(err)
		}
		if command.help != "" || strings.Join(command.pos, "|") != "child|--note|--boot|--ttl|-5|--help" {
			t.Fatalf("child arguments = %q, help = %q", command.pos, command.help)
		}
		if command.reservation.boot || command.reservation.ttl != 300 {
			t.Fatalf("child flags changed reservation: boot = %v, ttl = %v", command.reservation.boot, command.reservation.ttl)
		}
	}
}

func TestParseCLISeparatesHelpFromExecution(t *testing.T) {
	command, err := parseCLI([]string{"acquire", "--help"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(command.help, "--ttl") && !strings.Contains(command.help, "-ttl") {
		t.Fatalf("help omits lease options: %q", command.help)
	}
}

func TestParseCLIPreservesInterspersedFlagsAndDecimalIDs(t *testing.T) {
	command, err := parseCLI([]string{"renew", "0008", "--ttl", "2m"})
	if err != nil {
		t.Fatal(err)
	}
	if command.id != 8 || command.reservation.ttl != 120 {
		t.Fatalf("id = %d, ttl = %v", command.id, command.reservation.ttl)
	}
	command, err = parseCLI([]string{"config", "port", "-1"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(command.pos, "|") != "port|-1" {
		t.Fatalf("config arguments = %q", command.pos)
	}
}

func TestParseCLICollectsDeviceRequest(t *testing.T) {
	command, err := parseCLI([]string{
		"request-device", "--kind", "android", "--name", "QA",
		"--profile", "pixel", "--os", "35", "--image", "system-images;android-35;google_apis;arm64-v8a",
		"--reason", "integration",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := DeviceRequest{
		Kind: "android", Name: "QA", Profile: "pixel", OS: "35",
		Image: "system-images;android-35;google_apis;arm64-v8a", Reason: "integration",
	}
	if command.deviceRequest != want {
		t.Fatalf("request = %#v, want %#v", command.deviceRequest, want)
	}
}

func TestCLIErrorReportingDistinguishesRegistryAndOtherIO(t *testing.T) {
	pathErr := &os.PathError{Op: "open", Path: "/isolated/test", Err: os.ErrPermission}
	for _, tt := range []struct {
		name     string
		err      error
		registry bool
	}{
		{"registry filesystem", registryError{pathErr}, true},
		{"wrapped registry", fmt.Errorf("load settings: %w", registryError{pathErr}), true},
		{"sqlite", sqlite3.Error{Code: sqlite3.ErrCorrupt}, true},
		{"SDK filesystem", pathErr, false},
		{"output", &os.PathError{Op: "write", Path: "/isolated/stdout", Err: os.ErrClosed}, false},
		{"JSON", errors.New("invalid SDK JSON"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			if code := reportCLIError(&output, 0, tt.err); code != 1 {
				t.Fatalf("exit code = %d, want 1", code)
			}
			if got := strings.Contains(output.String(), "REGISTRY_UNAVAILABLE"); got != tt.registry {
				t.Fatalf("registry diagnostic = %v, want %v: %s", got, tt.registry, output.String())
			}
			if !strings.Contains(output.String(), tt.err.Error()) {
				t.Fatalf("original error omitted: %s", output.String())
			}
		})
	}
}

func TestCLIErrorReportingPreservesSignalAndChildExitCodes(t *testing.T) {
	for _, code := range []int{75, 124, 129, 130, 143} {
		for _, err := range []error{errors.New("boot canceled"), registryError{errors.New("cleanup failed")}, bad("interrupted startup")} {
			var output bytes.Buffer
			if got := reportCLIError(&output, code, err); got != code {
				t.Fatalf("reported %d with %v = %d", code, err, got)
			}
		}
	}
	var output bytes.Buffer
	if code := reportCLIError(&output, 0, bad("invalid flag")); code != 2 {
		t.Fatalf("usage exit code = %d, want 2", code)
	}
}

func TestParseCLIRejectsInvalidLeaseArguments(t *testing.T) {
	for _, args := range [][]string{
		{"acquire", "--kind", "ios", "--ttl", "30", "--pid", "000"},
		{"acquire", "--kind", "ios", "--ttl", "30", "--wait", "NaN"},
		{"history", "--limit", "0000"},
		{"history", "--limit", "1001"},
		{"renew", "8"},
		{"release", "8", "extra"},
		{"request-device", "--kind", "android", "--name", "test"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			if _, err := parseCLI(args); !isBad(err) {
				t.Fatalf("parse error = %v, want usage error", err)
			}
		})
	}
}
