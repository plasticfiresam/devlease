package devlease

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

var serviceIntegerPattern = regexp.MustCompile(`^\s+([0-9]+)(?:\s+#.*)?$`)

// serviceInteger reloads only the requested value: an invalid memory setting
// must not authorize or disable shutdown. Unknown keys and duplicate requested
// values are errors rather than an implicit policy change.
func serviceInteger(key string, fallback, minimum int) (int, error) {
	path := filepath.Join(homeDir(), ".devlease", "config.yaml")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return fallback, nil
	}
	if err != nil {
		return 0, err
	}
	if !utf8.Valid(data) {
		return 0, fmt.Errorf("%s: invalid UTF-8", path)
	}
	value, found := fallback, false
	// Match splitlines() in the original service, including lone CR and CRLF.
	for line := range strings.FieldsFuncSeq(string(data), func(r rune) bool {
		return strings.ContainsRune("\n\r\v\f\x1c\x1d\x1e\u0085\u2028\u2029", r)
	}) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, raw, ok := strings.Cut(line, ":")
		if !ok || (name != "idle_shutdown_minutes" && name != "memory_refresh_seconds") {
			return 0, fmt.Errorf("%s: expected idle_shutdown_minutes or memory_refresh_seconds", path)
		}
		if name != key {
			continue
		}
		match := serviceIntegerPattern.FindStringSubmatch(raw)
		if match == nil || found {
			return 0, fmt.Errorf("%s: expected one %s: <integer >= %d>", path, key, minimum)
		}
		parsed, err := strconv.Atoi(match[1])
		if err != nil || parsed < minimum {
			return 0, fmt.Errorf("%s: %s must be >= %d", path, key, minimum)
		}
		value, found = parsed, true
	}
	return value, nil
}

// idleShutdownSeconds returns zero when shutdown is explicitly disabled. Invalid
// policy is an error so callers never shut down under an unintended timeout.
func idleShutdownSeconds() (int, error) {
	minutes, err := serviceInteger("idle_shutdown_minutes", 60, 0)
	if err != nil {
		return 0, err
	}
	if minutes > int(^uint(0)>>1)/60 {
		return 0, fmt.Errorf("%s: idle_shutdown_minutes is too large", filepath.Join(homeDir(), ".devlease", "config.yaml"))
	}
	return minutes * 60, nil
}

// memoryRefreshSeconds reloads the shared metrics cadence, falling back to five
// seconds when the configuration is unavailable or invalid.
func memoryRefreshSeconds() int {
	seconds, err := serviceInteger("memory_refresh_seconds", 5, 1)
	if err != nil {
		return 5
	}
	return seconds
}
