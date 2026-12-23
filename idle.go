package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"time"
)

type idleKey struct {
	id   int
	port int
}

type idleRegistryError struct{ error }

// Unwrap preserves the registry failure while distinguishing it from SDK errors.
func (e *idleRegistryError) Unwrap() error { return e.error }

// Each SDK kind has its own observation window and lease cursor. A scan of one
// platform must never erase the other platform's running instances or history.
type idleObservation struct {
	since     map[idleKey]time.Time
	lastLease int
}

type idleMonitor struct {
	observations map[string]*idleObservation
	clock        func() time.Time
	list         func(context.Context, string) ([]Device, error)
	running      func(string, []Device) ([]Device, error)
	stop         func(Device, []*os.File, time.Time) error
}

func newIdleMonitor() *idleMonitor {
	return &idleMonitor{observations: make(map[string]*idleObservation), clock: time.Now, list: listDevices, running: runningDevices, stop: shutdownDevice}
}

func idleBusy(db *DB) (map[int]bool, error) {
	rows, err := db.All("SELECT device_id FROM leases WHERE released_at IS NULL OR cleanup_pending=1")
	if err != nil {
		return nil, err
	}
	ids := make(map[int]bool, len(rows))
	for _, row := range rows {
		ids[row.I("device_id")] = true
	}
	return ids, nil
}

func idleLeasedSince(db *DB, lastLease int) (map[int]bool, error) {
	rows, err := db.All("SELECT device_id FROM leases WHERE id>?", lastLease)
	if err != nil {
		return nil, err
	}
	ids := make(map[int]bool, len(rows))
	for _, row := range rows {
		ids[row.I("device_id")] = true
	}
	return ids, nil
}

type idleRegistrySnapshot struct {
	devices   map[string]Device
	busy      map[int]bool
	changed   map[int]bool
	lastLease int
}

func idleReadRegistry(db *DB, kind string, lastLease int, hasPrevious bool) (idleRegistrySnapshot, error) {
	registry := idleRegistrySnapshot{devices: make(map[string]Device)}
	err := db.Snapshot(func() error {
		rows, err := db.All("SELECT id,kind,native_id,port FROM devices WHERE kind=? AND present=1", kind)
		if err != nil {
			return err
		}
		for _, row := range rows {
			device := deviceFromRow(row)
			registry.devices[device.NativeID] = device
		}
		registry.busy, err = idleBusy(db)
		if err != nil {
			return err
		}
		if hasPrevious {
			registry.changed, err = idleLeasedSince(db, lastLease)
			if err != nil {
				return err
			}
		}
		latest, err := db.One("SELECT COALESCE(MAX(id),0) AS id FROM leases")
		if err != nil {
			return err
		}
		registry.lastLease = latest.I("id")
		return nil
	})
	return registry, err
}

// scan keeps observations in service memory, never inferring idle time from
// downtime or application activity. Every (device, observed port) has its own
// timer; port changes, observation gaps and even released leases reset it.
func (m *idleMonitor) scan(db *DB, kind string) (float64, error) {
	observation := m.observations[kind]
	if observation == nil {
		observation = &idleObservation{}
		m.observations[kind] = observation
	}
	previous := observation.since
	observation.since = make(map[idleKey]time.Time)
	inventory, err := m.list(context.Background(), kind)
	if err != nil {
		return 0, err
	}
	if err = registerDevices(context.Background(), db, kind, inventory); err != nil {
		return 0, err
	}
	synced, err := db.One("SELECT value FROM settings WHERE key=?", "synced_"+kind)
	if err != nil {
		return 0, err
	}
	if synced == nil {
		return 0, fmt.Errorf("missing discovery timestamp for %s", kind)
	}
	due := synced.F("value") + 60
	timeout, err := idleShutdownSeconds()
	if err != nil {
		return 0, err
	}
	if timeout == 0 {
		return due, nil
	}
	running, err := m.running(kind, inventory)
	if err != nil {
		return 0, err
	}
	if len(running) == 0 {
		observation.lastLease = 0
		return due, nil
	}
	registry, err := idleReadRegistry(db, kind, observation.lastLease, len(previous) > 0)
	if err != nil {
		return 0, err
	}
	observation.lastLease = registry.lastLease
	clock := m.clock()
	for _, instance := range running {
		device, ok := registry.devices[instance.NativeID]
		if !ok || registry.busy[device.ID] {
			continue
		}
		key := idleKey{device.ID, instance.Port}
		since, ok := previous[key]
		if !ok || registry.changed[key.id] {
			since = clock
		}
		if clock.Sub(since).Seconds() > float64(timeout) {
			stopped, err := m.shutdown(db, device, instance.Port, observation.lastLease)
			var registryError *idleRegistryError
			if errors.As(err, &registryError) {
				return 0, err
			}
			if err != nil {
				// Diagnostics are best effort; a failed SDK shutdown must not
				// prevent observing the remaining devices.
				_, _ = fmt.Fprintf(os.Stderr, "devlease: idle shutdown failed for %s: %v\n", instance.NativeID, err)
			} else if stopped {
				continue
			}
		}
		observation.since[key] = since
	}
	return due, nil
}

// shutdown acquires the writer lock first to see an acquisition's final commit.
// Android may run on another registry device's assigned port: reserve both
// identities. Keep every lock through SDK children, but not the SQLite writer.
func (m *idleMonitor) shutdown(db *DB, device Device, port, lastLease int) (bool, error) {
	locks := make([]*os.File, 0, 2)
	defer func() {
		for _, lock := range locks {
			// Lock release is best effort after the SDK operation; inherited
			// copies continue protecting any surviving command descendants.
			_ = lock.Close()
		}
	}()
	ready, operationError := false, false
	err := db.Tx(func() error {
		var observedPort any
		if device.Kind == "android" {
			observedPort = port
		}
		rows, err := db.All("SELECT id FROM devices WHERE (id=? AND present=1) OR (kind='android' AND port=? AND id!=?)", device.ID, observedPort, device.ID)
		if err != nil {
			return err
		}
		busy, err := idleBusy(db)
		if err != nil {
			return err
		}
		changed, err := idleLeasedSince(db, lastLease)
		if err != nil {
			return err
		}
		ids := make([]int, 0, len(rows))
		present := false
		for _, row := range rows {
			id := row.I("id")
			if id == device.ID {
				present = true
			}
			if busy[id] || changed[id] {
				return nil
			}
			ids = append(ids, id)
		}
		if !present {
			return nil
		}
		sort.Ints(ids)
		for _, id := range ids {
			lock, err := lockDevice(id, 0)
			if err != nil {
				operationError = true
				return err
			}
			if lock == nil {
				return nil
			}
			locks = append(locks, lock)
		}
		for _, id := range ids {
			busy, err := ownedBusy(id)
			if err != nil {
				operationError = true
				return err
			}
			if busy {
				return nil
			}
		}
		ready = true
		return nil
	})
	if err != nil {
		if !operationError {
			return false, &idleRegistryError{err}
		}
		return false, err
	}
	if !ready {
		return false, nil
	}
	device.Port = port
	if err := m.stop(device, locks, time.Now().Add(30*time.Second)); err != nil {
		return false, err
	}
	// Reporting cannot change the completed shutdown or its registry state.
	_, _ = fmt.Printf("devlease: shut down idle %s device %s\n", device.Kind, device.NativeID)
	return true, nil
}
