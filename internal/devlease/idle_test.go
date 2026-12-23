package devlease

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func idleTestDB(t *testing.T, android bool) (*DB, *idleMonitor, *time.Time, func() int) {
	t.Helper()
	serviceTestHome(t)
	t.Setenv("DEVLEASE_DIR", filepath.Join(t.TempDir(), "state"))
	fixture := filepath.Join(t.TempDir(), "fake.json")
	inventory := []Row{{"kind": "ios", "native_id": "PHONE", "name": "Phone", "profile": "phone", "os": "18"}}
	kind := "ios"
	if android {
		kind = "android"
		inventory = []Row{{"kind": "android", "native_id": "Pixel", "name": "Pixel", "profile": "phone", "os": "35"}, {"kind": "android", "native_id": "Other", "name": "Other", "profile": "phone", "os": "35"}}
	}
	data, err := json.Marshal(Row{"devices": inventory})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(fixture, data, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVLEASE_FAKE_FILE", fixture)
	db, err := openDB(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	monitor := newIdleMonitor()
	clock := time.Unix(100, 0)
	monitor.clock = func() time.Time { return clock }
	monitor.list = func(_ context.Context, got string) ([]Device, error) {
		if got != kind {
			t.Fatalf("kind = %s", got)
		}
		devices := make([]Device, len(inventory))
		for i, row := range inventory {
			devices[i] = deviceFromRow(row)
		}
		return devices, nil
	}
	monitor.observe = func(string, []Device) (map[string]runtimeObservation, error) {
		port := 0
		if android {
			port = 5554
		}
		return map[string]runtimeObservation{inventory[0].S("native_id"): power("running", port, "")}, nil
	}
	stopped := 0
	monitor.stop = func(d Device, locks []*os.File, _ time.Time) error {
		stopped++
		for _, lock := range locks {
			if lock == nil {
				t.Fatal("nil inherited lock")
			}
		}
		lock, err := lockDevice(d.ID, 0)
		if err != nil {
			return err
		}
		if lock != nil {
			if err := lock.Close(); err != nil {
				t.Fatal(err)
			}
			t.Fatal("shutdown did not retain device lock")
		}
		return nil
	}
	return db, monitor, &clock, func() int { return stopped }
}

func idleScan(t *testing.T, m *idleMonitor, db *DB, kind string) {
	t.Helper()
	if _, err := m.scan(db, kind); err != nil {
		t.Fatal(err)
	}
}

func addIdleTestLease(t *testing.T, db *DB, id int, released bool, pending bool) {
	t.Helper()
	var ended any
	if released {
		ended = now()
	}
	if err := db.Tx(func() error {
		_, err := db.Exec("INSERT INTO leases(device_id,holder,acquired_at,expires_at,released_at,cleanup_pending) VALUES(?,?,?,?,?,?)", id, "test", now(), now()+1000, ended, pending)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestIdleShortLeaseResetsTimerAndPolicyReloads(t *testing.T) {
	db, m, clock, stopped := idleTestDB(t, false)
	idleScan(t, m, db, "ios")
	d, err := db.One("SELECT id FROM devices WHERE native_id='PHONE'")
	if err != nil {
		t.Fatal(err)
	}
	addIdleTestLease(t, db, d.I("id"), true, false)
	*clock = clock.Add(60 * time.Second)
	idleScan(t, m, db, "ios")
	config := filepath.Join(homeDir(), ".devlease", "config.yaml")
	if err := os.WriteFile(config, []byte("idle_shutdown_minutes: 1\nmemory_refresh_seconds: invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	*clock = clock.Add(60 * time.Second)
	idleScan(t, m, db, "ios")
	if stopped() != 0 {
		t.Fatal("shutdown at threshold instead of strictly after it")
	}
	*clock = clock.Add(time.Second)
	idleScan(t, m, db, "ios")
	if stopped() != 1 {
		t.Fatalf("shutdowns = %d", stopped())
	}
}

func TestIdlePolicyDisabledInvalidAndRunningGapResetObservation(t *testing.T) {
	db, m, clock, stopped := idleTestDB(t, false)
	idleScan(t, m, db, "ios")
	config := filepath.Join(homeDir(), ".devlease", "config.yaml")
	if err := os.WriteFile(config, []byte("idle_shutdown_minutes: 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	*clock = clock.Add(4000 * time.Second)
	historyTestExec(t, db, "DELETE FROM settings WHERE key='runtime_ios'")
	idleScan(t, m, db, "ios")
	if got := controlState(t, db, "PHONE"); got.S("state") != "running" {
		t.Fatalf("disabled idle policy prevented discovery: %v", got)
	}
	if err := os.WriteFile(config, []byte("idle_shutdown_minutes: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.scan(db, "ios"); err == nil {
		t.Fatal("invalid policy allowed")
	}
	if got := controlState(t, db, "PHONE"); got.S("state") != "running" {
		t.Fatalf("invalid idle policy invalidated runtime: %v", got)
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	*clock = clock.Add(1000 * time.Second)
	idleScan(t, m, db, "ios")
	*clock = clock.Add(3600 * time.Second)
	idleScan(t, m, db, "ios")
	if stopped() != 0 {
		t.Fatal("disabled policy time counted")
	}
	m.observe = func(string, []Device) (map[string]runtimeObservation, error) { return nil, nil }
	*clock = clock.Add(time.Second)
	idleScan(t, m, db, "ios")
	m.observe = func(string, []Device) (map[string]runtimeObservation, error) {
		return map[string]runtimeObservation{"PHONE": power("running", 0, "")}, nil
	}
	*clock = clock.Add(time.Second)
	idleScan(t, m, db, "ios")
	*clock = clock.Add(3601 * time.Second)
	idleScan(t, m, db, "ios")
	if stopped() != 1 {
		t.Fatalf("shutdowns = %d", stopped())
	}
}

func TestIdlePendingCleanupAndDeviceLockReserveDevices(t *testing.T) {
	db, m, clock, stopped := idleTestDB(t, false)
	idleScan(t, m, db, "ios")
	d, err := db.One("SELECT id FROM devices WHERE native_id='PHONE'")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := lockDevice(d.I("id"), 0)
	if err != nil || lock == nil {
		t.Fatalf("lock = %v, %v", lock, err)
	}
	*clock = clock.Add(3601 * time.Second)
	idleScan(t, m, db, "ios")
	if stopped() != 0 {
		t.Fatal("busy device lock ignored")
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	addIdleTestLease(t, db, d.I("id"), true, true)
	*clock = clock.Add(60 * time.Second)
	idleScan(t, m, db, "ios")
	if stopped() != 0 {
		t.Fatal("pending cleanup ignored")
	}
	if err := db.Tx(func() error { _, err := db.Exec("UPDATE leases SET cleanup_pending=0"); return err }); err != nil {
		t.Fatal(err)
	}
	*clock = clock.Add(time.Second)
	idleScan(t, m, db, "ios")
	if stopped() != 0 {
		t.Fatal("reservation time counted as idle")
	}
	*clock = clock.Add(3601 * time.Second)
	idleScan(t, m, db, "ios")
	if stopped() != 1 {
		t.Fatalf("shutdowns = %d", stopped())
	}
}

func TestIdleKindsKeepIndependentObservationTimers(t *testing.T) {
	db, m, clock, _ := idleTestDB(t, false)
	inventory := map[string][]Device{
		"ios":     {{Kind: "ios", NativeID: "PHONE", Name: "Phone", Profile: "phone", OS: "18", Booted: true}},
		"android": {{Kind: "android", NativeID: "Pixel", Name: "Pixel", Profile: "phone", OS: "35", Booted: true}},
	}
	m.list = func(_ context.Context, kind string) ([]Device, error) { return inventory[kind], nil }
	m.observe = func(_ string, devices []Device) (map[string]runtimeObservation, error) {
		return map[string]runtimeObservation{devices[0].NativeID: power("running", devices[0].Port, "")}, nil
	}
	var stopped []string
	m.stop = func(d Device, _ []*os.File, _ time.Time) error {
		stopped = append(stopped, d.Kind)
		return nil
	}
	idleScan(t, m, db, "ios")
	*clock = clock.Add(30 * time.Minute)
	idleScan(t, m, db, "android")
	*clock = clock.Add(30*time.Minute + time.Second)
	idleScan(t, m, db, "ios")
	idleScan(t, m, db, "android")
	if len(stopped) != 1 || stopped[0] != "ios" {
		t.Fatalf("cross-kind observations reset or share timers: %v", stopped)
	}
	*clock = clock.Add(30 * time.Minute)
	idleScan(t, m, db, "android")
	if len(stopped) != 2 || stopped[1] != "android" {
		t.Fatalf("Android timer lost across iOS scans: %v", stopped)
	}
}

func TestIdleAmbiguousAVDResetsObservation(t *testing.T) {
	db, m, clock, _ := idleTestDB(t, true)
	pixel := power("running", 6000, "")
	m.observe = func(string, []Device) (map[string]runtimeObservation, error) {
		return map[string]runtimeObservation{"Pixel": pixel}, nil
	}
	var stopped []int
	m.stop = func(d Device, _ []*os.File, _ time.Time) error {
		stopped = append(stopped, d.Port)
		return nil
	}
	idleScan(t, m, db, "android")
	*clock = clock.Add(30 * time.Minute)
	pixel = power("unknown", 0, "Multiple emulators have this AVD identity")
	idleScan(t, m, db, "android")
	*clock = clock.Add(time.Hour)
	idleScan(t, m, db, "android")
	pixel = power("running", 6002, "")
	idleScan(t, m, db, "android")
	if len(stopped) != 0 {
		t.Fatalf("ambiguous device treated as idle: %v", stopped)
	}
	*clock = clock.Add(3601 * time.Second)
	idleScan(t, m, db, "android")
	if len(stopped) != 1 || stopped[0] != 6002 {
		t.Fatalf("wrong AVD after identity resolved: %v", stopped)
	}
}

func TestIdleManualAndroidPortLocksBothIDsAndRejectsLateLease(t *testing.T) {
	db, m, clock, _ := idleTestDB(t, true)
	m.observe = func(string, []Device) (map[string]runtimeObservation, error) { return nil, nil }
	idleScan(t, m, db, "android")
	pixel, err := db.One("SELECT * FROM devices WHERE native_id='Pixel'")
	if err != nil {
		t.Fatal(err)
	}
	other, err := db.One("SELECT * FROM devices WHERE native_id='Other'")
	if err != nil {
		t.Fatal(err)
	}
	observedPort := other.I("port")
	m.observe = func(string, []Device) (map[string]runtimeObservation, error) {
		return map[string]runtimeObservation{"Pixel": power("running", observedPort, "")}, nil
	}
	calls := 0
	m.stop = func(d Device, locks []*os.File, _ time.Time) error {
		calls++
		if d.Port != observedPort || len(locks) != 2 {
			t.Fatalf("shutdown = %v, %d locks", d, len(locks))
		}
		for _, id := range []int{pixel.I("id"), other.I("id")} {
			lock, err := lockDevice(id, 0)
			if err != nil {
				t.Fatal(err)
			}
			if lock != nil {
				if err := lock.Close(); err != nil {
					t.Fatal(err)
				}
				t.Fatalf("device %d unlocked", id)
			}
		}
		return nil
	}
	idleScan(t, m, db, "android")
	// Inject a lease after the scan snapshot, immediately before revalidation.
	m.clock = func() time.Time {
		addIdleTestLease(t, db, other.I("id"), true, false)
		m.clock = func() time.Time { return *clock }
		return *clock
	}
	*clock = clock.Add(3601 * time.Second)
	idleScan(t, m, db, "android")
	if calls != 0 {
		t.Fatal("late port-owner lease ignored")
	}
	*clock = clock.Add(60 * time.Second)
	idleScan(t, m, db, "android")
	if calls != 1 {
		t.Fatalf("shutdown calls = %d", calls)
	}
}
