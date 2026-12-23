package devlease

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// errSDKUnavailable marks expected SDK absence or unsuccessful discovery
// commands. Data decoding, registry and filesystem errors must not wrap it.
var errSDKUnavailable = errors.New("device SDK unavailable")

// backendCommand gives every protected lock to the command and its descendants.
// A timed-out orphan must keep those locks until it can no longer act on a device.
func backendCommand(ctx context.Context, args []string, input string, locks []*os.File, absent *regexp.Regexp) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	started := time.Now()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if input != "" {
		cmd.Stdin = strings.NewReader(input)
	}
	for _, lock := range locks {
		if lock != nil {
			cmd.ExtraFiles = append(cmd.ExtraFiles, lock)
		}
	}
	// An orphan may retain stdout as well as a lock. Bound pipe draining without
	// signalling that orphan or prematurely dropping its inherited reservation.
	cmd.WaitDelay = 100 * time.Millisecond
	err := cmd.Run()
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			budget := time.Since(started)
			if deadline, ok := ctx.Deadline(); ok {
				budget = deadline.Sub(started)
			}
			return "", false, fmt.Errorf("%s timed out after %gs: %w", strings.Join(args, " "), max(0, budget.Seconds()), ctx.Err())
		}
		return "", false, ctx.Err()
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if absent != nil && absent.MatchString(stderr.String()+stdout.String()) {
				return "", true, nil
			}
			// Run with redirected stderr does not populate ExitError.Stderr.
			// Preserve the diagnostic separately from the formatted command.
			exit.Stderr = stderr.Bytes()
			detail := stderr.String()
			if detail == "" {
				detail = stdout.String()
			}
			return "", false, fmt.Errorf("%s failed (%w): %s", strings.Join(args, " "), err, strings.TrimSpace(detail))
		}
		return "", false, fmt.Errorf("could not execute %s: %w", args[0], err)
	}
	return stdout.String(), false, nil
}

func backendRun(ctx context.Context, args []string, deadline time.Time, input string, locks []*os.File, absent *regexp.Regexp) (string, bool, error) {
	bounded, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	return backendCommand(bounded, args, input, locks, absent)
}

func sdkRoot() string {
	for _, key := range []string{"ANDROID_HOME", "ANDROID_SDK_ROOT"} {
		if value := os.Getenv(key); value != "" {
			return value
		}
	}
	return filepath.Join(homeDir(), "Library", "Android", "sdk")
}

func sdkTool(parts ...string) (string, error) {
	path := filepath.Join(append([]string{sdkRoot()}, parts...)...)
	if _, err := os.Stat(path); err == nil {
		return path, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	tool := parts[len(parts)-1]
	found, err := exec.LookPath(tool)
	if err == nil {
		return found, nil
	}
	if !errors.Is(err, exec.ErrNotFound) && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return "", fmt.Errorf("%w: %s not found under %s or in PATH", errSDKUnavailable, tool, sdkRoot())
}

func backendMinTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func backendShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}
