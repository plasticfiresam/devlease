package devlease

import (
	"context"
	"fmt"
	"os"
	"time"
)

func serial(d Device) string {
	return loadSerialOverrides().resolve(d)
}

func (overrides serialOverrides) resolve(d Device) string {
	if value, ok := overrides[d.NativeID]; ok {
		return value
	}
	if d.Kind == "android" {
		return fmt.Sprintf("emulator-%d", d.Port)
	}
	return d.NativeID
}

// listDevices returns SDK inventory, with Kind set on every device. Only an
// unavailable SDK or failed inventory command wraps errSDKUnavailable; malformed
// SDK data and filesystem errors remain visible to callers.
func listDevices(ctx context.Context, kind string) ([]Device, error) {
	if kind != "ios" && kind != "android" {
		return nil, bad("unknown device kind: %s", kind)
	}
	if path := os.Getenv("DEVLEASE_FAKE_FILE"); path != "" {
		return backendListFake(path, kind)
	}
	if kind == "ios" {
		return backendListIOS(ctx)
	}
	return backendListAndroid()
}

// observeDevices reports power independently of registry reservations. Ambiguous
// Android identities and transitional iOS phases never authorize an operation.
func observeDevices(kind string, inventory []Device) (map[string]runtimeObservation, error) {
	if kind != "ios" && kind != "android" {
		return nil, bad("unknown device kind: %s", kind)
	}
	if path := os.Getenv("DEVLEASE_FAKE_FILE"); path != "" {
		return backendObserveFake(path, kind, inventory)
	}
	if kind == "android" {
		return backendObserveAndroid(inventory)
	}
	observed := make(map[string]runtimeObservation, len(inventory))
	for _, device := range inventory {
		state := device.RuntimeState
		if device.Booted {
			state = "running"
		} else if state != "off" {
			state = "unknown"
		}
		observed[device.NativeID] = power(state, 0, "")
	}
	return observed, nil
}

func verifyAssignmentContext(ctx context.Context, d Device) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if path := os.Getenv("DEVLEASE_FAKE_FILE"); path != "" {
		if err := fakeOperation(ctx, path, "verify_assignment"); err != nil {
			return err
		}
		if d.Kind == "android" {
			return backendVerifyAssignmentFake(ctx, path, d)
		}
	}
	if d.Kind != "android" {
		return nil
	}
	// An unavailable listing cannot prove the port idle. Like the Python
	// client, still accept positive proof from the target's own console.
	idle, probeErr := idlePortsContext(ctx, []int{d.Port})
	if err := ctx.Err(); err != nil {
		return err
	}
	if probeErr == nil && idle[d.Port] {
		return nil
	}
	adb, err := sdkTool("platform-tools", "adb")
	if err != nil {
		return err
	}
	_, err = backendVerifyAVD(ctx, adb, d, time.Now().Add(3*time.Second), nil, nil)
	return err
}

// bootDeviceContext keeps bootstrap commands and the startup observer within one
// deadline and allows the CLI to cancel before exposing a partially booted lease.
func bootDeviceContext(ctx context.Context, d Device, lock *os.File, deadline time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if path := os.Getenv("DEVLEASE_FAKE_FILE"); path != "" {
		return backendFakeDeviceOperation(ctx, path, "boot", d, deadline)
	}
	var locks []*os.File
	if lock != nil {
		locks = []*os.File{lock}
	}
	switch d.Kind {
	case "ios":
		return backendBootIOS(ctx, d, locks, deadline)
	case "android":
		return backendBootAndroid(ctx, d, lock, locks, deadline)
	default:
		return bad("unknown device kind: %s", d.Kind)
	}
}

func shutdownDevice(d Device, locks []*os.File, deadline time.Time) error {
	if path := os.Getenv("DEVLEASE_FAKE_FILE"); path != "" {
		return backendFakeDeviceOperation(context.Background(), path, "shutdown", d, deadline)
	}
	switch d.Kind {
	case "ios":
		return backendShutdownIOS(d, locks, deadline)
	case "android":
		return backendShutdownAndroid(d, locks, deadline)
	default:
		return bad("unknown device kind: %s", d.Kind)
	}
}

func createDevice(req DeviceRequest) (string, error) {
	if req.Kind != "ios" && req.Kind != "android" {
		return "", bad("unknown device kind: %s", req.Kind)
	}
	if path := os.Getenv("DEVLEASE_FAKE_FILE"); path != "" {
		return backendCreateFake(path, req)
	}
	if req.Kind == "ios" {
		return backendCreateIOS(req)
	}
	return backendCreateAndroid(req)
}
