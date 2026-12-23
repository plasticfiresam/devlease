// Command devlease coordinates exclusive leases for iOS simulators and Android
// emulators through a shared local registry.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/mattn/go-sqlite3"
)

type exitError struct {
	code int
	msg  string
}

// Error returns the user-facing diagnostic without the CLI prefix.
func (e exitError) Error() string          { return e.msg }
func bad(format string, args ...any) error { return exitError{2, fmt.Sprintf(format, args...)} }
func isBad(err error) bool                 { var e exitError; return errors.As(err, &e) && e.code == 2 }

func emit(data any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	return enc.Encode(data)
}

const usage = `Usage: devlease <command> [options]
Lease iOS simulators and Android emulators.
  status, list [--json]        Show devices and queue
  acquire --kind ios|android --ttl DURATION [--boot] [--pid PID]
  run --kind ios|android --ttl DURATION [--boot] -- command [args...]
  release LEASE [--keep-booted]
  renew LEASE --ttl DURATION
  history [--json] [--limit N]
  apps list --kind KIND --device NATIVE_ID [--json]
  apps uninstall --kind KIND --device NATIVE_ID APP_ID [--yes]
  request-device --kind KIND --name NAME --profile MODEL --os OS --reason TEXT [--image PACKAGE]
  requests list | approve ID | reject ID
  db stats | prune [--dry-run]
  config [KEY [VALUE]]
  serve [--port PORT]
  service install|uninstall [--port PORT]
  hook pretool|probe
Durations: seconds, or use s, m, h. Run devlease <command> --help for options.`

func main() { os.Exit(entry(os.Args[1:])) }

func entry(args []string) int {
	if len(args) > 0 && args[0] == "__supervise" {
		return supervise(args[1:])
	}
	// Bash hooks avoid registry access, flag construction and signal handlers
	// until the guard determines that the command actually needs device state.
	if len(args) == 2 && args[0] == "hook" && (args[1] == "pretool" || args[1] == "probe") {
		return hook(args[1])
	}
	code, err := dispatch(args)
	if err == nil {
		return code
	}
	return reportCLIError(os.Stderr, code, err)
}

// reportCLIError never replaces an existing child or signal exit code with a
// cleanup error. Filesystem failures are registry failures only when the
// registry explicitly marked them; SDK, output and service IO remain distinct.
func reportCLIError(w io.Writer, code int, err error) int {
	if code == 0 {
		code = 1
		var status exitError
		if errors.As(err, &status) {
			code = status.code
		}
	}
	var regErr registryError
	var sqlErr sqlite3.Error
	if errors.As(err, &regErr) || errors.As(err, &sqlErr) {
		// Diagnostics are best effort: there is no further error channel when
		// stderr itself is unavailable. The original failure code is retained.
		_, _ = fmt.Fprintf(w, "devlease: REGISTRY_UNAVAILABLE: %v. Stop device work; restore registry access, then verify with devlease status --json.\n", err)
	} else {
		_, _ = fmt.Fprintln(w, "devlease:", err)
	}
	return code
}
