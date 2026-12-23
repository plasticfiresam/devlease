package devlease

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// A platform scan has one timestamp. A later manual operation overrides just
// its target, so it must carry its own timestamp, even across service restarts.
type runtimeObservation struct {
	State     string   `json:"state"`
	Port      *int     `json:"port"`
	Error     *string  `json:"error"`
	CheckedAt *float64 `json:"checked_at,omitempty"`
}

type runtimeCache struct {
	CheckedAt *float64                      `json:"checked_at"`
	Devices   map[string]runtimeObservation `json:"devices"`
	Error     *string                       `json:"error"`
}

func power(state string, port int, diagnostic string) runtimeObservation {
	item := runtimeObservation{State: state}
	if port != 0 {
		item.Port = &port
	}
	if diagnostic != "" {
		item.Error = &diagnostic
	}
	return item
}

func (o runtimeObservation) port() int {
	if o.Port == nil {
		return 0
	}
	return *o.Port
}

func cachedRuntime(db *DB, kind string) (runtimeCache, error) {
	row, err := db.One("SELECT value FROM settings WHERE key=?", "runtime_"+kind)
	if err != nil {
		return runtimeCache{}, err
	}
	if row == nil {
		diagnostic := "Not observed yet"
		return runtimeCache{Error: &diagnostic}, nil
	}
	var cache runtimeCache
	if err := json.Unmarshal([]byte(row.S("value")), &cache); err != nil {
		return cache, fmt.Errorf("invalid %s runtime observations: %w", kind, err)
	}
	return cache, nil
}

// view is a pure projection for status and HTTP. Never substitute a registry
// port for an observed one, or infer power from the presence of a lease.
func (c runtimeCache) view(kind, nativeID string, at float64) Row {
	item, ok := c.Devices[nativeID]
	if !ok {
		item = runtimeObservation{State: "unknown", Error: c.Error}
	}
	checked := item.CheckedAt
	if checked == nil {
		checked = c.CheckedAt
	}
	if checked == nil || at-*checked > 90 {
		item.State = "unknown"
		if checked != nil {
			diagnostic := "Runtime observation is stale"
			item.Error = &diagnostic
		}
	}
	view := Row{"state": item.State, "checked_at": checked, "port": nil, "serial": nil, "error": nil}
	if item.Error != nil {
		view["error"] = *item.Error
	}
	if item.State == "running" {
		if kind == "android" {
			view["port"] = item.port()
			view["serial"] = fmt.Sprintf("emulator-%d", item.port())
		} else {
			view["serial"] = nativeID
		}
	}
	return view
}

// save is called inside the same writer transaction that read the cache.
func (c runtimeCache) save(db *DB, kind string) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = db.Exec("INSERT OR REPLACE INTO settings(key,value) VALUES(?,?)", "runtime_"+kind, string(data))
	return err
}

// recordRuntime orders overlapping scans by start time, not completion time.
// A failed scan invalidates old facts but not a newer per-device action.
func recordRuntime(db *DB, kind string, started float64, observations map[string]runtimeObservation, failure error) error {
	return db.Tx(func() error {
		previous, err := cachedRuntime(db, kind)
		if err != nil || previous.CheckedAt != nil && *previous.CheckedAt > started {
			return err
		}
		if observations == nil {
			observations = make(map[string]runtimeObservation)
		}
		for id, item := range previous.Devices {
			if item.CheckedAt != nil && *item.CheckedAt > started {
				observations[id] = item
			}
		}
		cache := runtimeCache{CheckedAt: &started, Devices: observations}
		if failure != nil {
			diagnostic := failure.Error()
			cache.Error = &diagnostic
		}
		return cache.save(db, kind)
	})
}

func updateRuntime(db *DB, d Device, item runtimeObservation, manualStart bool) error {
	return db.Tx(func() error {
		cache, err := cachedRuntime(db, d.Kind)
		if err != nil {
			return err
		}
		at := now()
		item.CheckedAt = &at
		if cache.Devices == nil {
			cache.Devices = make(map[string]runtimeObservation)
		}
		cache.Devices[d.NativeID] = item
		if err := cache.save(db, d.Kind); err != nil {
			return err
		}
		if manualStart {
			_, err = db.Exec("INSERT OR REPLACE INTO settings(key,value) VALUES(?,?)", "manual_boot_"+strconv.Itoa(d.ID), strconv.FormatInt(time.Now().UnixNano(), 10))
		}
		return err
	})
}

type runtimeScanner struct {
	list    func(context.Context, string) ([]Device, error)
	observe func(string, []Device) (map[string]runtimeObservation, error)
}

func newRuntimeScanner() runtimeScanner {
	return runtimeScanner{list: listDevices, observe: observeDevices}
}

// refresh publishes observations before evaluating any idle policy. An invalid
// or disabled idle timeout does not suspend power discovery.
func (s runtimeScanner) refresh(db *DB, kind string) (map[string]runtimeObservation, error) {
	started := now()
	ctx := context.Background()
	inventory, err := s.list(ctx, kind)
	if err == nil {
		err = registerDevices(ctx, db, kind, inventory)
	}
	var observations map[string]runtimeObservation
	if err == nil {
		observations, err = s.observe(kind, inventory)
	}
	if err != nil {
		return nil, errors.Join(err, recordRuntime(db, kind, started, nil, err))
	}
	return observations, recordRuntime(db, kind, started, observations, nil)
}

func refreshDevices(db *DB, kind string) error {
	_, err := newRuntimeScanner().refresh(db, kind)
	return err
}
