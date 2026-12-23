package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"
)

type deviceOperation struct {
	Action     string
	AppID      string
	Confirm    bool
	Generation *int
}

func exactDevice(db *DB, kind, nativeID string) (int, error) {
	if (kind != "ios" && kind != "android") || nativeID == "" {
		return 0, bad("kind and exact native ID are required")
	}
	if err := syncDevices(context.Background(), db, kind, false); err != nil {
		return 0, err
	}
	row, err := db.One("SELECT id FROM devices WHERE kind=? AND native_id=? AND present=1", kind, nativeID)
	if err != nil {
		return 0, err
	}
	if row == nil {
		return 0, bad("no device with that exact native ID")
	}
	return row.I("id"), nil
}

func availableDevice(db *DB, id int) (Device, error) {
	row, err := db.One(`SELECT d.*, EXISTS(SELECT 1 FROM leases WHERE device_id=d.id AND
		(released_at IS NULL OR cleanup_pending=1)) AS busy FROM devices d WHERE id=? AND present=1`, id)
	if err != nil {
		return Device{}, err
	}
	if row == nil {
		return Device{}, bad("device is no longer installed")
	}
	if row.B("busy") {
		return Device{}, bad("device is leased or reserved for cleanup")
	}
	return deviceFromRow(row), nil
}

// A manually booted emulator may be using another AVD's assigned port. Hold
// every affected device lock in ID order, from the final registry check until
// the SDK operation finishes. No SDK command runs inside the transaction.
type deviceLocks struct {
	files  []*os.File
	target *os.File
}

func (l *deviceLocks) close() {
	for _, f := range l.files {
		_ = f.Close()
	}
}

func (l *deviceLocks) reserve(db *DB, d Device, port int, idle *idleObservation) error {
	return db.Tx(func() error {
		current, err := availableDevice(db, d.ID)
		if err != nil {
			return err
		}
		if d.Kind != current.Kind || d.NativeID != current.NativeID || d.Port != current.Port {
			return bad("device assignment changed; retry the operation")
		}
		rows, err := db.All(`SELECT id, EXISTS(SELECT 1 FROM leases WHERE device_id=d.id AND
			(released_at IS NULL OR cleanup_pending=1)) AS busy FROM devices d
			WHERE id=? OR (?='android' AND kind='android' AND port IN (?,?)) ORDER BY id`, d.ID, d.Kind, d.Port, port)
		if err != nil {
			return err
		}
		if idle != nil {
			if err := idle.revalidate(db, d.ID, rows); err != nil {
				return err
			}
		}
		for _, row := range rows {
			if row.B("busy") {
				return bad("device or Android port is leased or reserved for cleanup")
			}
			id := row.I("id")
			lock, err := lockDevice(id, 0)
			if err != nil {
				return err
			}
			if lock == nil {
				return bad("device is busy with another operation")
			}
			l.files = append(l.files, lock)
			if id == d.ID {
				l.target = lock
			}
			busy, err := ownedBusy(id)
			if err != nil {
				return err
			}
			if busy {
				return bad("device has an unfinished owned process")
			}
		}
		return nil
	})
}

func observeTarget(d Device) (runtimeObservation, error) {
	inventory, err := listDevices(context.Background(), d.Kind)
	if err != nil {
		return runtimeObservation{}, err
	}
	items, err := observeDevices(d.Kind, inventory)
	if err != nil {
		return runtimeObservation{}, err
	}
	if current, ok := items[d.NativeID]; ok {
		return current, nil
	}
	return power("unknown", 0, ""), nil
}

func (op deviceOperation) validate() error {
	switch op.Action {
	case "start", "shutdown", "apps":
		return nil
	case "uninstall":
		if !op.Confirm {
			return bad("uninstall deletes application data; explicit confirmation is required")
		}
		if !validAppID(op.AppID) {
			return fmt.Errorf("malformed application ID")
		}
		return nil
	default:
		return bad("unknown device action")
	}
}

// operateDevice never trusts a cached power state, holder label or browser
// lease ID. Discovery identifies the port; a second scan checks it under lock.
func operateDevice(db *DB, id int, op deviceOperation) (Row, error) {
	if err := op.validate(); err != nil {
		return nil, err
	}
	d, err := availableDevice(db, id)
	if err != nil {
		return nil, err
	}
	started := now()
	first, err := observeTarget(d)
	if err != nil {
		return nil, errors.Join(err, recordRuntime(db, d.Kind, started, nil, err))
	}
	port := d.Port
	if first.State == "running" {
		port = first.port()
	}
	var locks deviceLocks
	defer locks.close()
	if err := locks.reserve(db, d, port, nil); err != nil {
		return nil, err
	}
	current, err := observeTarget(d)
	if err != nil {
		return nil, powerFailure(db, d, err)
	}
	if first.State != current.State || first.port() != current.port() {
		return nil, errors.Join(bad("device runtime changed; retry the operation"), updateRuntime(db, d, current, false))
	}
	if current.State == "unknown" {
		return nil, errors.Join(bad("device runtime is unknown; rescan before operating"), updateRuntime(db, d, current, false))
	}
	d.Port = port
	if op.Action == "apps" || op.Action == "uninstall" {
		return op.appOperation(db, d, locks.files, current)
	}
	current, err = locks.changePower(d, current, op.Action)
	if err != nil {
		return nil, powerFailure(db, d, err)
	}
	if err := updateRuntime(db, d, current, op.Action == "start"); err != nil {
		return nil, err
	}
	return operationResult(d, current, nil), nil
}

func powerFailure(db *DB, d Device, failure error) error {
	return errors.Join(failure, updateRuntime(db, d, power("unknown", 0, failure.Error()), false))
}

func operationResult(d Device, current runtimeObservation, appID any) Row {
	return Row{"status": "ok", "device": d.ID, "native_id": d.NativeID, "runtime": current, "app_id": appID}
}

func (l *deviceLocks) changePower(d Device, current runtimeObservation, action string) (runtimeObservation, error) {
	if action == "shutdown" {
		if current.State == "running" {
			if err := shutdownDevice(d, l.files, time.Now().Add(30*time.Second)); err != nil {
				return current, err
			}
		}
		return power("off", 0, ""), nil
	}
	if current.State != "running" {
		ctx := context.Background()
		if d.Kind == "android" {
			if err := verifyAssignmentContext(ctx, d); err != nil {
				return current, err
			}
		}
		if err := bootDeviceContext(ctx, d, l.target, time.Now().Add(120*time.Second)); err != nil {
			return current, err
		}
	}
	return power("running", d.Port, ""), nil
}

func (op deviceOperation) appOperation(db *DB, d Device, locks []*os.File, current runtimeObservation) (Row, error) {
	// Refusing removal is not evidence that power changed.
	if err := updateRuntime(db, d, current, false); err != nil {
		return nil, err
	}
	if current.State != "running" {
		return nil, bad("apps require a running device")
	}
	row, err := db.One("SELECT value FROM settings WHERE key=?", "last_lease_"+strconv.Itoa(d.ID))
	if err != nil {
		return nil, err
	}
	generation := 0
	if row != nil {
		generation, err = strconv.Atoi(row.S("value"))
		if err != nil {
			return nil, err
		}
	}
	if op.Generation != nil && *op.Generation != generation {
		return nil, bad("Device was leased since this list was loaded. Refresh apps and confirm again.")
	}
	if op.Action == "apps" {
		apps, err := listApps(d, locks)
		if err != nil {
			return nil, err
		}
		return Row{"device": d.ID, "native_id": d.NativeID, "kind": d.Kind, "serial": serial(d), "generation": generation, "apps": apps}, nil
	}
	if err := uninstallApp(d, op.AppID, locks); err != nil {
		return nil, err
	}
	return operationResult(d, current, op.AppID), nil
}
