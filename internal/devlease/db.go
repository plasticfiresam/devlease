package devlease

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
)

//go:embed schema.sql
var schema string

const schemaVersion = 3

// Keep the predicate identical to the leases_busy partial index. An ended
// lease reserves its device until cleanup has been confirmed.
const busyLease = `(released_at IS NULL OR cleanup_pending=1)`

var (
	defaults = map[string]int{"max_ttl": 1800, "limit_ios": 2, "limit_android": 2, "max_devices_ios": 8, "max_devices_android": 4, "min_free_gb": 20, "history_retention_days": 14, "port": 7788}
	kinds    = []string{"ios", "android"}
)

// homeDir resolves the login directory when a service has no HOME. Never
// interpret a missing or relative HOME as the caller's working directory.
func homeDir() string {
	if dir, err := os.UserHomeDir(); err == nil && filepath.IsAbs(dir) {
		return dir
	}
	if account, err := user.Current(); err == nil && filepath.IsAbs(account.HomeDir) {
		return account.HomeDir
	}
	return ""
}

// stateDir is shared by the CLI, hook, supervisor and service.
func stateDir() string {
	if d := os.Getenv("DEVLEASE_DIR"); d != "" {
		return d
	}
	return homeDir() + "/.cache/devlease"
}

// stateFile deliberately leaves ".." for the kernel: filepath.Join would
// collapse a preceding symlink before traversing it. Names are internal.
func stateFile(name string) string { return stateDir() + "/" + name }

// SQLite and fsnotify normalize paths internally. Resolve symlinks before
// either can collapse a ".." component and select a different registry.
func registryDirectory() (string, error) {
	path := stateDir()
	if !strings.Contains(path, "..") {
		return filepath.Abs(path)
	}
	if !filepath.IsAbs(path) {
		// PWD can itself be a symlink. Resolve it and the relative components
		// together, before any lexical cleanup of the parent traversal.
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = cwd + "/" + path
	}
	return filepath.EvalSymlinks(path)
}

func now() float64                    { return float64(time.Now().UnixNano()) / 1e9 }
func seconds(n float64) time.Duration { return time.Duration(n * 1e9) }

// Row retains SQL NULL and exact column names at the JSON boundary.
type Row map[string]any

// S reads an optional string. A missing or NULL column returns the empty string.
func (r Row) S(key string) string { s, _ := r[key].(string); return s }

// I normalizes SQLite integers and JSON numbers at the storage boundary.
// It is not a validator for user-supplied values or machine limits.
func (r Row) I(key string) int {
	switch n := r[key].(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case bool:
		if n {
			return 1
		}
	case string:
		i, _ := strconv.Atoi(n)
		return i
	}
	return 0
}

// F decodes fractional timestamps including settings stored as text.
func (r Row) F(key string) float64 {
	switch n := r[key].(type) {
	case float64:
		return n
	case string:
		f, _ := strconv.ParseFloat(n, 64)
		return f
	}
	return float64(r.I(key))
}

// B reads a JSON boolean or an SQLite integer flag.
func (r Row) B(key string) bool { return r.I(key) != 0 }

// DB owns one SQLite connection per CLI invocation or HTTP request.
// Do not share it between goroutines: transactions span multiple statements.
type DB struct {
	*sql.DB
	writerTimeout time.Duration
}

type registryError struct{ error }

// Unwrap exposes the original OS or SQLite error to callers.
func (e registryError) Unwrap() error { return e.error }

// openDB validates the service's home before any registry, cache or SDK path
// can be used, then establishes WAL and migrates older databases if needed.
func openDB(timeout time.Duration) (*DB, error) {
	if homeDir() == "" {
		return nil, registryError{errors.New("cannot determine an absolute home directory")}
	}
	db, err := connectRegistry(timeout)
	if err != nil {
		return nil, registryError{err}
	}
	return db, nil
}

func connectRegistry(timeout time.Duration) (*DB, error) {
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return nil, err
	}
	dir, err := registryDirectory()
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.Join(dir, "devlease.db"), RawQuery: fmt.Sprintf("_busy_timeout=%d", timeout.Milliseconds())}
	raw, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	raw.SetMaxOpenConns(1)
	db := &DB{DB: raw, writerTimeout: timeout}
	var v int
	err = db.QueryRow("PRAGMA user_version").Scan(&v)
	if err == nil && v < schemaVersion {
		err = db.migrate()
	}
	// Let SQLite coordinate recovery and migration. Once WAL is initialized,
	// bound writer contention by elapsed time, not the sum of requested sleeps.
	if err == nil {
		_, err = db.Exec("PRAGMA busy_timeout=0")
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// All materializes a result and releases its cursor before the next query
// on this connection. Empty results serialize as an array, not null.
func (db *DB) All(query string, args ...any) ([]Row, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	values := make([]any, len(cols))
	dest := make([]any, len(cols))
	for i := range values {
		dest[i] = &values[i]
	}
	out := []Row{}
	for rows.Next() {
		if err = rows.Scan(dest...); err != nil {
			return nil, err
		}
		r := make(Row, len(cols))
		for i, k := range cols {
			r[k] = values[i]
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// One returns the first matching row or nil if the query matched nothing.
func (db *DB) One(query string, args ...any) (Row, error) {
	rows, err := db.All(query, args...)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

// Cfg defaults only absent settings. A failed read must not silently authorize
// extra devices, a longer lease or the removal of retained history.
func (db *DB) Cfg(key string) (int, error) {
	var value int
	err := db.QueryRow("SELECT value FROM settings WHERE key=?", key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		if fallback, ok := defaults[key]; ok {
			return fallback, nil
		}
	}
	if err != nil {
		return 0, registryError{fmt.Errorf("read setting %s: %w", key, err)}
	}
	if err := validateSetting(key, value); err != nil {
		return 0, registryError{err}
	}
	return value, nil
}

func validateSetting(key string, value int) error {
	if key == "history_retention_days" && (value < 1 || value > 36500) {
		return errors.New("history_retention_days must be between 1 and 36500")
	}
	return nil
}

func (db *DB) begin(statement string) error {
	deadline := time.Now().Add(db.writerTimeout)
	for delay := time.Millisecond; ; delay = min(50*time.Millisecond, delay*2) {
		_, err := db.Exec(statement)
		if err == nil {
			return nil
		}
		// Only retry obtaining the writer lock. Never replay a transaction:
		// its callback may have acquired device locks or published an ID.
		var e sqlite3.Error
		remaining := time.Until(deadline)
		if statement != "BEGIN IMMEDIATE" || remaining <= 0 || !errors.As(err, &e) || e.Code != sqlite3.ErrBusy {
			return err
		}
		time.Sleep(min(delay, remaining))
	}
}

func (db *DB) transaction(begin string, fn func() error) error {
	if err := db.begin(begin); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = db.Exec("ROLLBACK") // Preserve the original transaction failure.
		}
	}()
	if err := fn(); err != nil {
		return err
	}
	_, err := db.Exec("COMMIT")
	committed = err == nil
	return err
}

// Tx reserves the writer before invoking fn and rolls back on error or panic.
// Never call the SDK or wait for a device lock inside the callback.
func (db *DB) Tx(fn func() error) error { return db.transaction("BEGIN IMMEDIATE", fn) }

// Snapshot keeps related reads on one WAL snapshot without reserving the
// writer. Finish the callback before making external observations.
func (db *DB) Snapshot(fn func() error) error { return db.transaction("BEGIN", fn) }

func (db *DB) migrate() error {
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		return err
	}
	return db.Tx(func() error {
		var v int
		if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v >= schemaVersion {
			return err
		}
		if v == 2 {
			// Do not rebuild AUTOINCREMENT tables: pruning may have removed
			// the highest issued ID. Old leases have no guard ownership proof.
			_, err := db.Exec("ALTER TABLE leases ADD COLUMN hook_owner TEXT; PRAGMA user_version=3")
			return err
		}
		// Older registries predate AUTOINCREMENT and lifecycle columns. Copy only
		// columns present in both versions, preserving all externally visible IDs.
		for _, stmt := range strings.Split(schema, ";") {
			stmt = strings.TrimSpace(stmt)
			if stmt == "" {
				continue
			}
			if strings.Contains(stmt, "AUTOINCREMENT") {
				prefix, _, _ := strings.Cut(stmt, "(")
				parts := strings.Fields(prefix)
				table := parts[len(parts)-1]
				old, err := db.All("PRAGMA table_info(" + table + ")")
				if err != nil {
					return err
				}
				if len(old) > 0 {
					if _, err = db.Exec(strings.Replace(stmt, table+"(", "new_"+table+"(", 1)); err != nil {
						return err
					}
					cols, err := db.All("PRAGMA table_info(new_" + table + ")")
					if err != nil {
						return err
					}
					names := map[string]bool{}
					for _, r := range old {
						names[r.S("name")] = true
					}
					var fields []string
					for _, r := range cols {
						if name := r.S("name"); names[name] {
							fields = append(fields, name)
						}
					}
					f := strings.Join(fields, ",")
					if _, err = db.Exec(fmt.Sprintf("INSERT INTO new_%[1]s(%[2]s) SELECT %[2]s FROM %[1]s; DROP TABLE %[1]s; ALTER TABLE new_%[1]s RENAME TO %[1]s", table, f)); err != nil {
						return err
					}
					continue
				}
			}
			if _, err := db.Exec(stmt); err != nil {
				return err
			}
		}
		if _, err := db.Exec(`UPDATE leases SET lease_port=(SELECT port FROM devices WHERE id=leases.device_id) WHERE lease_port IS NULL AND device_id IN (SELECT id FROM devices WHERE kind='android')`); err != nil {
			return err
		}
		if r, err := db.One("PRAGMA foreign_key_check"); err != nil {
			return err
		} else if r != nil {
			return fmt.Errorf("inconsistent lease history")
		}
		_, err := db.Exec(fmt.Sprintf("PRAGMA user_version=%d", schemaVersion))
		return err
	})
}
