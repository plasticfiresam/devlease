package devlease

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// Device is a single SDK target. ID is the registry key; NativeID is the
// stable platform identifier. A zero Port means no emulator port is assigned.
type Device struct {
	ID                                int
	Kind, NativeID, Name, Profile, OS string
	Port                              int
	Booted                            bool
	RuntimeState                      string
}

func deviceFromRow(r Row) Device {
	return Device{
		ID: r.I("id"), NativeID: r.S("native_id"), Kind: r.S("kind"),
		Name: r.S("name"), Profile: r.S("profile"), OS: r.S("os"),
		Port: r.I("port"), Booted: r.B("booted"),
	}
}

// Lease is the public CLI and HTTP lease view. Null facts, in particular
// historical Android serials without a recorded port, must remain null.
type Lease struct {
	ID             int      `json:"lease"`
	Kind           string   `json:"kind"`
	Device         string   `json:"device"`
	NativeID       string   `json:"id"`
	Serial         *string  `json:"serial"`
	Profile        string   `json:"profile"`
	OS             string   `json:"os"`
	ExpiresAt      float64  `json:"expires_at"`
	Holder         string   `json:"holder"`
	ReleasedAt     *float64 `json:"released_at"`
	EndReason      *string  `json:"end_reason"`
	CleanupPending bool     `json:"cleanup_pending"`
	CleanupError   *string  `json:"cleanup_error"`
}

// lockDevice returns nil without error on contention. A caller in a write
// transaction may probe with zero wait but must never wait for the SDK.
func lockDevice(id int, wait time.Duration) (*os.File, error) {
	f, err := os.OpenFile(stateFile(fmt.Sprintf("device-%d.lock", id)), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		if time.Until(deadline) <= 0 {
			f.Close()
			return nil, nil
		}
		time.Sleep(min(10*time.Millisecond, time.Until(deadline)))
	}
}

func syncDevices(ctx context.Context, db *DB, kind string, force bool) error {
	if !force {
		r, err := db.One("SELECT value FROM settings WHERE key=?", "synced_"+kind)
		if err != nil {
			return err
		}
		if now()-r.F("value") < 60 {
			return nil
		}
	}
	inv, err := listDevices(ctx, kind)
	if err != nil {
		return err
	}
	return registerDevices(ctx, db, kind, inv)
}

// Probe before taking SQLite's writer lock. Retain the former AVD's lock
// until COMMIT: discovery must not reassign the port during a late shutdown.
func androidPorts(ctx context.Context, db *DB, inventory []Device, locks *[]*os.File) (map[int]int, []int, error) {
	rows, err := db.All(`SELECT id,native_id,port,EXISTS(SELECT 1 FROM leases WHERE device_id=devices.id AND ` + busyLease + `) AS busy FROM devices WHERE kind='android' AND port IS NOT NULL`)
	if err != nil {
		return nil, nil, err
	}
	missing := map[string]bool{}
	for _, d := range inventory {
		missing[d.NativeID] = true
	}
	used := map[int]bool{}
	candidates := map[int]int{}
	var check []int
	for _, r := range rows {
		port, id := r.I("port"), r.I("id")
		used[port] = true
		if missing[r.S("native_id")] {
			delete(missing, r.S("native_id"))
			continue
		}
		if r.B("busy") {
			continue
		}
		lock, err := lockDevice(id, 0)
		if err != nil {
			return nil, nil, err
		}
		if lock == nil {
			continue
		}
		*locks = append(*locks, lock)
		groups, err := ownedGroups(id)
		if err != nil {
			return nil, nil, err
		}
		if len(groups) == 0 {
			candidates[port] = id
			check = append(check, port)
		}
	}
	if len(missing) > 0 {
		for p := 5554; p < 5700; p += 2 {
			if !used[p] {
				check = append(check, p)
			}
		}
	}
	if len(check) == 0 {
		return nil, nil, nil
	}
	idle := idlePorts(ctx, check)
	var ports []int
	freed := map[int]int{}
	for _, p := range check {
		if idle[p] {
			ports = append(ports, p)
			if id := candidates[p]; id != 0 {
				freed[p] = id
			}
		}
	}
	sort.Ints(ports)
	return freed, ports, nil
}

func registerDevices(ctx context.Context, db *DB, kind string, inventory []Device) error {
	var locks []*os.File
	defer func() {
		for _, l := range locks {
			l.Close()
		}
	}()
	var freed map[int]int
	var ports []int
	var err error
	if kind == "android" {
		freed, ports, err = androidPorts(ctx, db, inventory, &locks)
		if err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return db.Tx(func() error {
		return updateInventory(db, kind, inventory, freed, ports)
	})
}

// updateInventory reconciles one platform atomically with pending creations.
func updateInventory(db *DB, kind string, inventory []Device, freed map[int]int, ports []int) error {
	for port, id := range freed {
		if _, err := db.Exec(`UPDATE devices SET port=NULL WHERE id=? AND port=? AND NOT EXISTS (SELECT 1 FROM leases WHERE device_id=devices.id AND `+busyLease+`)`, id, port); err != nil {
			return err
		}
	}
	rows, err := db.All("SELECT id,native_id,port,present FROM devices WHERE kind=?", kind)
	if err != nil {
		return err
	}
	existing := map[string]Row{}
	used := map[int]bool{}
	for _, d := range rows {
		existing[d.S("native_id")] = d
		if d["port"] != nil {
			used[d.I("port")] = true
		}
	}
	for _, d := range inventory {
		name := d.NativeID
		port := existing[name]["port"]
		delete(existing, name)
		if kind == "android" && port == nil {
			for len(ports) > 0 && used[ports[0]] {
				ports = ports[1:]
			}
			if len(ports) == 0 {
				if len(used) == 0 {
					return fmt.Errorf("%w: no free Android emulator ports", errSDKUnavailable)
				}
				continue
			}
			port = ports[0]
			used[ports[0]] = true
			ports = ports[1:]
		}
		_, err = db.Exec(`INSERT INTO devices(kind,native_id,name,profile,os,port) VALUES(?,?,?,?,?,?)
				ON CONFLICT(kind,native_id) DO UPDATE SET name=excluded.name,profile=excluded.profile,
				os=excluded.os,port=excluded.port,present=1`, kind, name, d.Name, d.Profile, d.OS, port)
		if err != nil {
			return err
		}
	}
	for _, d := range existing {
		if d.B("present") {
			if _, err = db.Exec("UPDATE devices SET present=0 WHERE id=?", d["id"]); err != nil {
				return err
			}
		}
	}
	at := now()
	_, err = db.Exec(`UPDATE requests SET status='created',result='ok',decided_at=? WHERE kind=? AND status='approved' AND created_native_id IN (SELECT native_id FROM devices WHERE kind=? AND present=1)`, at, kind, kind)
	if err != nil {
		return err
	}
	_, err = db.Exec("INSERT OR REPLACE INTO settings(key,value) VALUES(?,?)", "synced_"+kind, strconv.FormatFloat(at, 'f', -1, 64))
	return err
}

func leaseView(db *DB, id int, overrides serialOverrides) (*Lease, error) {
	var l Lease
	var port *int
	err := db.QueryRow(`SELECT l.id,d.kind,d.name,d.native_id,d.profile,d.os,l.expires_at,l.holder,
		l.released_at,l.end_reason,l.cleanup_pending,l.cleanup_error,
		COALESCE(l.lease_port,CASE WHEN l.released_at IS NULL THEN d.port END)
		FROM leases l JOIN devices d ON d.id=l.device_id WHERE l.id=?`, id).Scan(
		&l.ID, &l.Kind, &l.Device, &l.NativeID, &l.Profile, &l.OS, &l.ExpiresAt, &l.Holder,
		&l.ReleasedAt, &l.EndReason, &l.CleanupPending, &l.CleanupError, &port)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, bad("no lease %d", id)
	}
	if err != nil {
		return nil, err
	}
	d := Device{Kind: l.Kind, NativeID: l.NativeID}
	if port != nil {
		d.Port = *port
	}
	if l.Kind != "android" || port != nil {
		value := overrides.resolve(d)
		l.Serial = &value
	}
	return &l, nil
}

func requests(db *DB) ([]Row, error) {
	return db.All(`SELECT id,kind,name,profile,os,image,holder,reason,status,result,created_at,decided_at FROM requests ORDER BY id DESC LIMIT 30`)
}

func state(db *DB) (Row, error) {
	overrides := loadSerialOverrides()
	out := Row{}
	err := db.Snapshot(func() error {
		at := now()
		out["now"] = at
		caches := make(map[string]runtimeCache, 2)
		devices, err := db.All(`SELECT d.*, CAST(last.value AS INTEGER) AS last_lease_id,
			l.id AS lease_id,l.holder,l.pid,l.note,l.acquired_at,l.expires_at,l.released_at,l.end_reason,
			l.pid_start,l.run_owner,l.cleanup_pending,l.cleanup_shutdown,l.cleanup_error,l.wait_seconds,l.context
			FROM devices d LEFT JOIN (SELECT device_id,MAX(id) AS lease_id FROM leases
			WHERE ` + busyLease + ` GROUP BY device_id) busy ON busy.device_id=d.id
			LEFT JOIN leases l ON l.id=busy.lease_id LEFT JOIN settings last ON last.key='last_lease_' || d.id
			WHERE d.present=1 ORDER BY d.kind,d.name`)
		if err != nil {
			return err
		}
		for i, d := range devices {
			device := deviceFromRow(d)
			cache, ok := caches[device.Kind]
			if !ok {
				cache, err = cachedRuntime(db, device.Kind)
				if err != nil {
					return err
				}
				caches[device.Kind] = cache
			}
			item := Row{"serial": overrides.resolve(device), "lease": nil, "runtime": cache.view(device.Kind, device.NativeID, at)}
			for _, k := range []string{"id", "kind", "native_id", "name", "profile", "os", "port", "present", "last_lease_id"} {
				item[k] = d[k]
				delete(d, k)
			}
			if d["lease_id"] != nil {
				d["id"] = d["lease_id"]
				delete(d, "lease_id")
				d["device_id"] = item["id"]
				d["cleanup_pending"] = d.B("cleanup_pending")
				item["lease"] = d
			}
			devices[i] = item
		}
		out["devices"] = devices
		if out["waiters"], err = db.All("SELECT * FROM waiters ORDER BY id"); err != nil {
			return err
		}
		if out["requests"], err = requests(db); err != nil {
			return err
		}
		if out["history"], err = db.All(`SELECT l.id,l.holder,l.note,l.acquired_at,l.released_at,l.end_reason,d.name FROM leases l JOIN devices d ON d.id=l.device_id WHERE l.released_at IS NOT NULL ORDER BY l.id DESC LIMIT 20`); err != nil {
			return err
		}
		limits := make(map[string]int, 3)
		for _, key := range []string{"max_ttl", "limit_ios", "limit_android"} {
			limits[key], err = db.Cfg(key)
			if err != nil {
				return err
			}
		}
		out["limits"] = limits
		return nil
	})
	return out, err
}
