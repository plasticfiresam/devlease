package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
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
	boots     map[int]string
	lastLease int
}

type idleMonitor struct {
	observations map[string]*idleObservation
	clock        func() time.Time
	runtimeScanner
	stop func(Device, []*os.File, time.Time) error
}

func newIdleMonitor() *idleMonitor {
	return &idleMonitor{observations: make(map[string]*idleObservation), clock: time.Now, runtimeScanner: newRuntimeScanner(), stop: shutdownDevice}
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
	boots     map[int]string
	busy      map[int]bool
	changed   map[int]bool
	lastLease int
}

func idleReadRegistry(db *DB, kind string, lastLease int, hasPrevious bool) (idleRegistrySnapshot, error) {
	registry := idleRegistrySnapshot{devices: make(map[string]Device), boots: make(map[int]string)}
	err := db.Snapshot(func() error {
		rows, err := db.All(`SELECT d.id,d.kind,d.native_id,d.port,s.value AS boot FROM devices d
			LEFT JOIN settings s ON s.key='manual_boot_' || d.id WHERE d.kind=? AND d.present=1`, kind)
		if err != nil {
			return err
		}
		for _, row := range rows {
			device := deviceFromRow(row)
			registry.devices[device.NativeID] = device
			registry.boots[device.ID] = row.S("boot")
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
	observed, err := m.refresh(db, kind)
	if err != nil {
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
	if len(observed) == 0 {
		observation.lastLease = 0
		return due, nil
	}
	registry, err := idleReadRegistry(db, kind, observation.lastLease, len(previous) > 0)
	if err != nil {
		return 0, err
	}
	observation.lastLease = registry.lastLease
	lastBoots := observation.boots
	observation.boots = registry.boots
	clock := m.clock()
	for nativeID, instance := range observed {
		device, ok := registry.devices[nativeID]
		if !ok || instance.State != "running" || registry.busy[device.ID] {
			continue
		}
		key := idleKey{device.ID, instance.port()}
		since, ok := previous[key]
		if !ok || registry.changed[key.id] || lastBoots[key.id] != registry.boots[key.id] {
			since = clock
		}
		if clock.Sub(since).Seconds() > float64(timeout) {
			stopped, err := m.shutdown(db, device, key.port, observation)
			var registryError *idleRegistryError
			if errors.As(err, &registryError) {
				return 0, err
			}
			if err != nil {
				// Diagnostics are best effort; a failed SDK shutdown must not
				// prevent observing the remaining devices.
				_, _ = fmt.Fprintf(os.Stderr, "devlease: idle shutdown failed for %s: %v\n", nativeID, err)
			} else if stopped {
				continue
			}
		}
		observation.since[key] = since
	}
	return due, nil
}

// revalidate closes the gap between the idle snapshot and lock acquisition.
// Even a lease that has already ended or a start on a running device counts.
func (o *idleObservation) revalidate(db *DB, id int, rows []Row) error {
	boot, err := db.One("SELECT value FROM settings WHERE key=?", "manual_boot_"+strconv.Itoa(id))
	if err != nil {
		return err
	}
	if boot.S("value") != o.boots[id] {
		return bad("device started since last observation")
	}
	changed, err := idleLeasedSince(db, o.lastLease)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if changed[row.I("id")] {
			return bad("device leased since last observation")
		}
	}
	return nil
}

func (m *idleMonitor) shutdown(db *DB, device Device, port int, observation *idleObservation) (bool, error) {
	var locks deviceLocks
	defer locks.close()
	if err := locks.reserve(db, device, port, observation); err != nil {
		if isBad(err) {
			return false, nil
		}
		return false, &idleRegistryError{err}
	}
	device.Port = port
	if err := m.stop(device, locks.files, time.Now().Add(30*time.Second)); err != nil {
		return false, err
	}
	if err := updateRuntime(db, device, power("off", 0, ""), false); err != nil {
		return false, &idleRegistryError{err}
	}
	// Reporting cannot change the completed shutdown or its registry state.
	_, _ = fmt.Printf("devlease: shut down idle %s device %s\n", device.Kind, device.NativeID)
	return true, nil
}
