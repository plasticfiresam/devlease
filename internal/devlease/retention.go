package devlease

import (
	"database/sql"
	"errors"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	retentionDay   = 86400
	retentionBatch = 100
)

var retentionTables = []struct {
	name     string
	eligible string
}{
	{"leases", `released_at <= :cutoff AND cleanup_pending=0
		AND NOT EXISTS (SELECT 1 FROM lease_runs WHERE lease_id=leases.id
			AND (finished_at IS NULL OR finished_at > :cutoff))
		AND NOT EXISTS (SELECT 1 FROM lease_events WHERE lease_id=leases.id AND at > :cutoff)`},
	{"requests", `status IN ('created','failed','rejected') AND decided_at <= :cutoff`},
}

func stats(db *DB) (Row, error) {
	counts := Row{}
	err := db.Snapshot(func() error {
		for _, table := range []string{"devices", "leases", "lease_runs", "lease_events", "requests", "waiters"} {
			row, err := db.One("SELECT count(*) AS n FROM " + table)
			if err != nil {
				return err
			}
			counts[table] = row.I("n")
		}
		days, err := db.Cfg("history_retention_days")
		if err != nil {
			return err
		}
		counts["history_retention_days"] = days
		pages, err := db.One("PRAGMA page_count")
		if err != nil {
			return err
		}
		size, err := db.One("PRAGMA page_size")
		if err != nil {
			return err
		}
		counts["size_bytes"] = pages.I("page_count") * size.I("page_size")
		return nil
	})
	return counts, err
}

func retentionPruneBatch(db *DB, table, eligible string, cutoff float64, after int, counts Row, dryRun bool) (int, error) {
	rows, err := db.All("SELECT id FROM "+table+" WHERE id > :after AND "+eligible+" ORDER BY id LIMIT :size",
		sql.Named("after", after), sql.Named("cutoff", cutoff), sql.Named("size", retentionBatch))
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	ids := make([]any, len(rows))
	for i, row := range rows {
		ids[i] = row.I("id")
	}
	slots := strings.Repeat("?,", len(ids)-1) + "?"
	if table == "leases" {
		for _, child := range []string{"lease_events", "lease_runs"} {
			where := "FROM " + child + " WHERE lease_id IN (" + slots + ")"
			var count int
			if dryRun {
				row, err := db.One("SELECT count(*) AS n "+where, ids...)
				if err != nil {
					return 0, err
				}
				count = row.I("n")
			} else {
				result, err := db.Exec("DELETE "+where, ids...)
				if err != nil {
					return 0, err
				}
				affected, err := result.RowsAffected()
				if err != nil {
					return 0, err
				}
				count = int(affected)
			}
			counts[child] = counts.I(child) + count
		}
	}
	if !dryRun {
		if _, err := db.Exec("DELETE FROM "+table+" WHERE id IN ("+slots+")", ids...); err != nil {
			return 0, err
		}
	}
	counts[table] = counts.I(table) + len(ids)
	if len(ids) == retentionBatch {
		return rows[len(rows)-1].I("id"), nil
	}
	return 0, nil
}

// prune uses the same eligibility criteria for preview and deletion. Recheck
// retention inside every write batch to honor a concurrent policy change.
func prune(db *DB, dryRun bool) (Row, error) {
	counts := Row{"leases": 0, "lease_events": 0, "lease_runs": 0, "requests": 0}
	at := now()
	if dryRun {
		err := db.Snapshot(func() error {
			days, err := db.Cfg("history_retention_days")
			if err != nil {
				return err
			}
			cutoff := at - float64(days)*retentionDay
			for _, table := range retentionTables {
				after := 0
				for {
					var err error
					after, err = retentionPruneBatch(db, table.name, table.eligible, cutoff, after, counts, true)
					if err != nil {
						return err
					}
					if after == 0 {
						break
					}
				}
			}
			return nil
		})
		return counts, err
	}
	for _, table := range retentionTables {
		after := 0
		for {
			// Release the writer between batches; eligibility and deletion remain atomic.
			err := db.Tx(func() error {
				days, err := db.Cfg("history_retention_days")
				if err != nil {
					return err
				}
				cutoff := at - float64(days)*retentionDay
				after, err = retentionPruneBatch(db, table.name, table.eligible, cutoff, after, counts, false)
				return err
			})
			if err != nil {
				return counts, err
			}
			if after == 0 {
				break
			}
		}
	}
	return counts, nil
}

// pruneIfDue serializes automatic passes; a failed pass remains due.
func pruneIfDue(db *DB) error {
	at := now()
	due := func() (bool, error) {
		row, err := db.One("SELECT value FROM settings WHERE key='last_prune'")
		if err != nil || row == nil {
			return row == nil, err
		}
		previous, err := strconv.ParseFloat(row.S("value"), 64)
		return at-previous >= retentionDay, err
	}
	needed, err := due()
	if err != nil || !needed {
		return err
	}
	// Whole passes serialize without monopolizing SQLite between their batches.
	lock, err := os.OpenFile(stateFile("prune.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil
		}
		return err
	}
	needed, err = due()
	if err != nil || !needed {
		return err
	}
	if _, err := prune(db, false); err != nil {
		return err
	}
	return db.Tx(func() error {
		_, err := db.Exec("INSERT OR REPLACE INTO settings(key,value) VALUES('last_prune',?)", strconv.FormatFloat(at, 'g', -1, 64))
		return err
	})
}
