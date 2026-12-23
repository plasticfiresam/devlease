package devlease

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func controlState(t *testing.T, db *DB, name string) Row {
	t.Helper()
	out, err := state(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, device := range out["devices"].([]Row) {
		if device.S("native_id") == name {
			return device["runtime"].(Row)
		}
	}
	t.Fatalf("device %s missing from state", name)
	return nil
}

func TestDelayedScanCannotOverwriteManualPower(t *testing.T) {
	db, _, _, _ := idleTestDB(t, false)
	id, err := exactDevice(db, "ios", "PHONE")
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"start", "shutdown"} {
		if _, err := operateDevice(db, id, deviceOperation{Action: action}); err != nil {
			t.Fatal(err)
		}
	}
	if err := recordRuntime(db, "ios", now()-1, map[string]runtimeObservation{"PHONE": power("running", 0, "")}, nil); err != nil {
		t.Fatal(err)
	}
	if got := controlState(t, db, "PHONE"); got.S("state") != "off" || got["serial"] != nil {
		t.Fatalf("delayed scan overrode shutdown: %v", got)
	}
}

func TestCachedRuntimeFromPythonExpiresWithoutDiscovery(t *testing.T) {
	db, _, _, _ := idleTestDB(t, true)
	if _, err := exactDevice(db, "android", "Pixel"); err != nil {
		t.Fatal(err)
	}
	cache, err := json.Marshal(Row{"checked_at": now() - 91, "devices": Row{
		"Pixel": Row{"state": "running", "port": 5558, "error": nil},
		"Other": Row{"state": "running", "port": 5560, "checked_at": now()},
	}})
	if err != nil {
		t.Fatal(err)
	}
	historyTestExec(t, db, "INSERT OR REPLACE INTO settings VALUES ('runtime_android',?)", string(cache))
	if err := os.Remove(os.Getenv("DEVLEASE_FAKE_FILE")); err != nil {
		t.Fatal(err)
	}
	stale := controlState(t, db, "Pixel")
	if stale.S("state") != "unknown" || stale["port"] != nil || stale["serial"] != nil || stale.S("error") != "Runtime observation is stale" {
		t.Fatalf("stale runtime = %v", stale)
	}
	fresh := controlState(t, db, "Other")
	if fresh.S("serial") != "emulator-5560" || fresh.I("port") != 5560 || fresh.S("state") != "running" {
		t.Fatalf("newer per-device observation lost: %v", fresh)
	}
}

func TestManualStartRestartsIdleInterval(t *testing.T) {
	db, monitor, clock, stopped := idleTestDB(t, false)
	idleScan(t, monitor, db, "ios")
	id, err := exactDevice(db, "ios", "PHONE")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := operateDevice(db, id, deviceOperation{Action: "start"}); err != nil {
		t.Fatal(err)
	}
	*clock = clock.Add(3601 * time.Second)
	idleScan(t, monitor, db, "ios")
	if stopped() != 0 {
		t.Fatal("manual start inherited previous idle time")
	}
	*clock = clock.Add(3601 * time.Second)
	idleScan(t, monitor, db, "ios")
	if stopped() != 1 || controlState(t, db, "PHONE").S("state") != "off" {
		t.Fatal("idle shutdown not published")
	}
}

func TestAndroidControlProtectsObservedPortOwner(t *testing.T) {
	db, _, _, _ := idleTestDB(t, true)
	pixel, err := exactDevice(db, "android", "Pixel")
	if err != nil {
		t.Fatal(err)
	}
	other, err := db.One("SELECT id, port FROM devices WHERE native_id='Other'")
	if err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("DEVLEASE_FAKE_FILE")
	payload, err := json.Marshal(Row{"devices": []Row{{"kind": "android", "native_id": "Pixel", "booted": true, "running_port": other.I("port")}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	lock, err := lockDevice(other.I("id"), 0)
	if err != nil || lock == nil {
		t.Fatalf("lock = %v, %v", lock, err)
	}
	for _, action := range []string{"apps", "shutdown"} {
		if _, err := operateDevice(db, pixel, deviceOperation{Action: action}); !isBad(err) {
			t.Fatalf("%s ignored busy observed port: %v", action, err)
		}
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	apps, err := operateDevice(db, pixel, deviceOperation{Action: "apps"})
	if err != nil || apps.S("serial") != "emulator-5556" {
		t.Fatalf("apps = %v, %v", apps, err)
	}
	addIdleTestLease(t, db, other.I("id"), true, true)
	if _, err := operateDevice(db, pixel, deviceOperation{Action: "shutdown"}); !isBad(err) {
		t.Fatalf("ignored pending cleanup: %v", err)
	}
}

func TestManualStartBetweenIdleSnapshotAndReservation(t *testing.T) {
	db, m, clock, stopped := idleTestDB(t, false)
	idleScan(t, m, db, "ios")
	id, err := exactDevice(db, "ios", "PHONE")
	if err != nil {
		t.Fatal(err)
	}
	m.clock = func() time.Time {
		m.clock = func() time.Time { return *clock }
		if _, err := operateDevice(db, id, deviceOperation{Action: "start"}); err != nil {
			t.Fatal(err)
		}
		return *clock
	}
	*clock = clock.Add(3601 * time.Second)
	idleScan(t, m, db, "ios")
	*clock = clock.Add(time.Minute)
	idleScan(t, m, db, "ios")
	if stopped() != 0 {
		t.Fatal("late manual start was shut down as idle")
	}
}

func TestRuntimeChangesWhileAcquiringReservation(t *testing.T) {
	root := backendTestEnv(t)
	db := historyTestDB(t)
	t.Setenv("SCAN", filepath.Join(root, "first"))
	backendTestTool(t, filepath.Join(root, "bin", "xcrun"), `if [ "$2" != list ]; then exit 90; fi
if [ -e "$SCAN" ]; then state=Shutdown; else state=Booted; : > "$SCAN"; fi
printf '{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":"test","name":"Phone","state":"%s"}]}}' "$state"`)
	_, err := operateDevice(db, 1, deviceOperation{Action: "shutdown"})
	if !isBad(err) || controlState(t, db, "test").S("state") != "off" {
		t.Fatalf("mismatched second observation: %v", err)
	}
}

func TestControlsNeverActOnUnverifiedRuntime(t *testing.T) {
	for _, tc := range []struct {
		name, fixture, diagnostic string
		badRequest                bool
	}{
		{"removed since sync", `{"devices":[]}`, "runtime is unknown", true},
		{"mid transition", `{"devices":[{"kind":"ios","native_id":"PHONE","runtime_state":"unknown"}]}`, "runtime is unknown", true},
		{"discovery failed", `{"devices":[],"runtime_error":"no SDK"}`, "no SDK", false},
		{"shutdown failed", `{"devices":[{"kind":"ios","native_id":"PHONE","booted":true}],"shutdown_error":"busy SDK"}`, "busy SDK", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, m, _, _ := idleTestDB(t, false)
			idleScan(t, m, db, "ios")
			id, err := exactDevice(db, "ios", "PHONE")
			if err != nil {
				t.Fatal(err)
			}
			path := os.Getenv("DEVLEASE_FAKE_FILE")
			if err := os.WriteFile(path, []byte(tc.fixture), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err = operateDevice(db, id, deviceOperation{Action: "shutdown"})
			if err == nil || !strings.Contains(err.Error(), tc.diagnostic) || isBad(err) != tc.badRequest {
				t.Fatalf("unexpected shutdown result: %v", err)
			}
			if got := controlState(t, db, "PHONE"); got.S("state") != "unknown" || got["serial"] != nil {
				t.Fatalf("continued advertising a running device: %v", got)
			}
			if _, err := os.Stat(backendFakeLogPath(path)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected successful operation: %v", err)
			}
		})
	}
}

func TestManualAndroidBootRefusesReusedPort(t *testing.T) {
	db, _, _, _ := idleTestDB(t, true)
	id, err := exactDevice(db, "android", "Pixel")
	if err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("DEVLEASE_FAKE_FILE")
	data := `{"devices":[{"kind":"android","native_id":"Pixel"}],"busy_ports":[5554]}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := operateDevice(db, id, deviceOperation{Action: "start"}); err == nil || !strings.Contains(err.Error(), "port in use") {
		t.Fatalf("boot on occupied port: %v", err)
	}
	if got := controlState(t, db, "Pixel"); got.S("state") != "unknown" || got["port"] != nil {
		t.Fatalf("occupied port published: %v", got)
	}
}

func TestControlHonorsUnfinishedOwnedProcess(t *testing.T) {
	db, _, _, _ := idleTestDB(t, false)
	id, err := exactDevice(db, "ios", "PHONE")
	if err != nil {
		t.Fatal(err)
	}
	record := stateFile("process-" + strconv.Itoa(id) + "-starting.json")
	if err := os.WriteFile(record, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	token, err := os.Create(ownedTokenPath(record))
	if err != nil {
		t.Fatal(err)
	}
	defer closeOwnedFile(token)
	if err := unix.Flock(int(token.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if _, err := operateDevice(db, id, deviceOperation{Action: "start"}); !isBad(err) || !strings.Contains(err.Error(), "unfinished owned process") {
		t.Fatalf("start ignored a live token: %v", err)
	}
	if _, err := os.Stat(record); err != nil {
		t.Fatalf("discarded live ownership: %v", err)
	}
}

func TestDamagedGenerationDoesNotAuthorizeRemoval(t *testing.T) {
	db, _, _, _ := idleTestDB(t, false)
	id, err := exactDevice(db, "ios", "PHONE")
	if err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("DEVLEASE_FAKE_FILE")
	data := `{"devices":[{"kind":"ios","native_id":"PHONE","booted":true}],"apps":{"PHONE":[{"id":"com.demo.app","type":"user"}]}}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	key := "last_lease_" + strconv.Itoa(id)
	historyTestExec(t, db, `INSERT INTO settings VALUES(?,'corrupt')`, key)
	op := deviceOperation{Action: "uninstall", AppID: "com.demo.app", Confirm: true, Generation: intPtr(0)}
	if _, err := operateDevice(db, id, op); err == nil || isBad(err) {
		t.Fatalf("accepted damaged generation: %v", err)
	}
	historyTestExec(t, db, `UPDATE settings SET value='1' WHERE key=?`, key)
	result, err := operateDevice(db, id, deviceOperation{Action: "apps"})
	if err != nil || len(result["apps"].([]installedApp)) != 1 {
		t.Fatalf("app lost on bad marker: %v, %v", result, err)
	}
}

func TestOlderFailedScanCannotInvalidateNewerPlatformObservation(t *testing.T) {
	db, m, _, _ := idleTestDB(t, false)
	idleScan(t, m, db, "ios")
	if err := recordRuntime(db, "ios", now()-10, nil, errors.New("old failure")); err != nil {
		t.Fatal(err)
	}
	if got := controlState(t, db, "PHONE"); got.S("state") != "running" || got["error"] != nil {
		t.Fatalf("new scan overwritten: %v", got)
	}
}

func TestIdleShutdownFailureRetriesOnNextScan(t *testing.T) {
	db, m, clock, stopped := idleTestDB(t, false)
	idleScan(t, m, db, "ios")
	stop := m.stop
	m.stop = func(Device, []*os.File, time.Time) error { return errors.New("shutdown failed") }
	*clock = clock.Add(3601 * time.Second)
	idleScan(t, m, db, "ios")
	if got := controlState(t, db, "PHONE"); got.S("state") != "running" {
		t.Fatalf("failed shutdown reported as off: %v", got)
	}
	m.stop = stop
	*clock = clock.Add(30 * time.Second)
	idleScan(t, m, db, "ios")
	if stopped() != 1 || controlState(t, db, "PHONE").S("state") != "off" {
		t.Fatal("failed shutdown was not retried")
	}
}

func TestIdleShutdownCannotPublishSuccessIfRuntimeCommitFails(t *testing.T) {
	db, m, clock, _ := idleTestDB(t, false)
	idleScan(t, m, db, "ios")
	m.stop = func(Device, []*os.File, time.Time) error {
		historyTestExec(t, db, `CREATE TRIGGER reject_state BEFORE INSERT ON settings
			WHEN NEW.key='runtime_ios' BEGIN SELECT RAISE(ABORT,'no space for runtime'); END`)
		return nil
	}
	*clock = clock.Add(3601 * time.Second)
	if _, err := m.scan(db, "ios"); err == nil || !strings.Contains(err.Error(), "no space for runtime") {
		t.Fatalf("registry error hidden as a successful scan: %v", err)
	}
	historyTestExec(t, db, "DROP TRIGGER reject_state")
	id, err := exactDevice(db, "ios", "PHONE")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := operateDevice(db, id, deviceOperation{Action: "start"}); err != nil {
		t.Fatalf("failed publication leaked the reservation: %v", err)
	}
}

func TestLockedDiscoveryFailureInvalidatesCachedPower(t *testing.T) {
	root := backendTestEnv(t)
	db := historyTestDB(t)
	if err := recordRuntime(db, "ios", now(), map[string]runtimeObservation{"test": power("running", 0, "")}, nil); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SCAN", filepath.Join(root, "scanned"))
	backendTestTool(t, filepath.Join(root, "bin", "xcrun"), `if [ -e "$SCAN" ]; then echo 'discovery failed' >&2; exit 1; fi
: > "$SCAN"
echo '{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":"test","name":"Phone","state":"Booted"}]}}'`)
	if _, err := operateDevice(db, 1, deviceOperation{Action: "apps"}); err == nil {
		t.Fatal("failed scan allowed app access")
	}
	if current := controlState(t, db, "test"); current.S("state") != "unknown" || current.S("error") == "" {
		t.Fatalf("power after failure: %v", current)
	}
}
