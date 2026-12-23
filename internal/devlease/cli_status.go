package devlease

import (
	"context"
	"errors"
	"fmt"
	"os"
)

func showStatus(db *DB, asJSON bool) error {
	for _, kind := range kinds {
		// An absent optional SDK must not hide the rest of the registry. Invalid
		// SDK JSON, filesystem failures and registry errors are not absence.
		if err := syncDevices(context.Background(), db, kind, false); err != nil && !errors.Is(err, errSDKUnavailable) {
			return err
		}
	}
	if err := maintain(db, "status"); err != nil {
		return err
	}
	data, err := state(db)
	if err != nil {
		return err
	}
	if asJSON {
		return emit(data)
	}
	for _, d := range data["devices"].([]Row) {
		who := "free"
		if lease, ok := d["lease"].(Row); ok {
			who = describeStatusLease(lease, data.F("now"))
		}
		if _, err := fmt.Fprintf(os.Stdout, "%-8s%-34s%-6s%s\n", d.S("kind"), d.S("name"), d.S("os"), who); err != nil {
			return err
		}
	}
	for _, w := range data["waiters"].([]Row) {
		if _, err := fmt.Fprintf(os.Stdout, "waiting: %s %s %s - %s: %s\n", w.S("kind"), w.S("profile"), w.S("os"), w.S("holder"), w.S("note")); err != nil {
			return err
		}
	}
	return nil
}

func describeStatusLease(lease Row, at float64) string {
	if lease.B("cleanup_pending") {
		message := lease.S("cleanup_error")
		if message == "" {
			message = "shutdown in progress"
		}
		return fmt.Sprintf("cleanup pending for lease #%d: %s; Next: devlease release %d, then devlease status --json", lease.I("id"), message, lease.I("id"))
	}
	left := max(0, int(lease.F("expires_at")-at))
	return fmt.Sprintf("lease #%d held by %s for another %dm %ds: %s", lease.I("id"), lease.S("holder"), left/60, left%60, lease.S("note"))
}
