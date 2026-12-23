package devlease

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMissingAndroidSDKCannotAuthorizeOrRunOperations(t *testing.T) {
	root := backendTestEnv(t)
	t.Setenv("ANDROID_HOME", "")
	t.Setenv("ANDROID_SDK_ROOT", "")
	d := Device{Kind: "android", NativeID: "Pixel", Port: 5554}
	deadline := time.Now().Add(time.Second)
	if items, err := observeDevices("android", nil); err != nil || len(items) != 0 {
		t.Fatalf("empty AVD inventory needs no adb: %v, %v", items, err)
	}
	_, scanErr := observeDevices("android", []Device{d})
	for action, err := range map[string]error{
		"discover": scanErr,
		"assign":   verifyAssignmentContext(t.Context(), d),
		"boot":     bootDeviceContext(t.Context(), d, nil, deadline),
		"shutdown": shutdownDevice(d, nil, deadline),
	} {
		if !errors.Is(err, errSDKUnavailable) || !strings.Contains(err.Error(), filepath.Join(root, "Library", "Android", "sdk")) {
			t.Errorf("%s did not diagnose missing SDK: %v", action, err)
		}
	}
}

func TestADBInventoryFailureIsNotAnEmptyPool(t *testing.T) {
	for _, tc := range []struct{ name, script, diagnostic string }{
		{"daemon failed", `echo 'daemon failed' >&2; exit 1`, "daemon failed"},
		{"invalid port", `printf 'List of devices attached\nemulator-99999999999999999999999999 device\n'`, "invalid emulator port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := backendTestEnv(t)
			backendTestTool(t, filepath.Join(root, "bin", "adb"), tc.script)
			observed, err := observeDevices("android", []Device{{NativeID: "Pixel"}})
			if err == nil || !strings.Contains(err.Error(), tc.diagnostic) || observed != nil {
				t.Fatalf("incomplete inventory produced a power state: %v, %v", observed, err)
			}
			ports, err := idlePortsContext(t.Context(), []int{5554})
			if err == nil || !strings.Contains(err.Error(), tc.diagnostic) || ports[5554] {
				t.Fatalf("unverified port advertised free: %v, %v", ports, err)
			}
		})
	}
}

func TestAndroidBootRequiresTimeAndEmulatorAfterNegativeProbe(t *testing.T) {
	root := backendTestEnv(t)
	backendTestTool(t, filepath.Join(root, "bin", "adb"), "echo 0")
	d := Device{Kind: "android", NativeID: "Pixel", Port: 5554}
	if err := bootDeviceContext(t.Context(), d, nil, time.Now().Add(-time.Second)); err == nil || !strings.Contains(err.Error(), "boot budget") {
		t.Fatalf("boot exceeded budget: %v", err)
	}
	if err := bootDeviceContext(t.Context(), d, nil, time.Now().Add(time.Second)); !errors.Is(err, errSDKUnavailable) || !strings.Contains(err.Error(), "emulator not found") {
		t.Fatalf("missing emulator reported ready: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := verifyAssignmentContext(ctx, d); !errors.Is(err, context.Canceled) {
		t.Fatalf("assigned on cancellation: %v", err)
	}
	if ports, err := idlePortsContext(ctx, []int{5554}); !errors.Is(err, context.Canceled) || ports[5554] {
		t.Fatalf("canceled probe: %v, %v", ports, err)
	}
}

func TestAndroidCreationRequiresInstalledManagerAndSuccessfulExit(t *testing.T) {
	root := backendTestEnv(t)
	image := filepath.Join(root, "sdk", "system-images", "android-35", "google_apis", "x86_64")
	if err := os.MkdirAll(image, 0o700); err != nil {
		t.Fatal(err)
	}
	req := DeviceRequest{Kind: "android", Name: "New", Profile: "pixel", OS: "35", Image: "system-images;android-35;google_apis;x86_64"}
	if id, err := createDevice(req); !errors.Is(err, errSDKUnavailable) || id != "" {
		t.Fatalf("missing manager created %q: %v", id, err)
	}
	backendTestTool(t, filepath.Join(root, "bin", "avdmanager"), "echo 'insufficient disk space' >&2; exit 1")
	if id, err := createDevice(req); err == nil || !strings.Contains(err.Error(), "insufficient disk space") || id != "" {
		t.Fatalf("manager failure returned %q: %v", id, err)
	}
}

func TestIOSCreationRejectsUnusableTypesOrMissingIdentity(t *testing.T) {
	const valid = `{"devicetypes":[{"name":"Phone","identifier":"type.phone"}]}`
	for _, tc := range []struct{ name, listing, create, diagnostic string }{
		{"list failed", `echo 'list failed' >&2; exit 1`, "", "list failed"},
		{"invalid JSON", `echo '{'`, "", "decode simctl device types"},
		{"missing inventory", `echo '{}'`, "", "no device types"},
		{"missing identifier", `echo '{"devicetypes":[{"name":"Phone"}]}'`, "", "missing name or identifier"},
		{"create failed", `echo '` + valid + `'`, `echo 'runtime unavailable' >&2; exit 1`, "runtime unavailable"},
		{"blank identifier", `echo '` + valid + `'`, `echo ' '`, "empty device identifier"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := backendTestEnv(t)
			backendTestTool(t, filepath.Join(root, "bin", "xcrun"), `if [ "$2" = list ]; then `+tc.listing+`; exit 0; fi
: > "$HOME/created"
`+tc.create)
			id, err := createDevice(DeviceRequest{Kind: "ios", Profile: "Phone", Name: "Test", OS: "27.0"})
			if id != "" || err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatalf("unconfirmed simulator identity %q: %v", id, err)
			}
			if _, err := os.Stat(filepath.Join(root, "created")); tc.create == "" && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("attempted creation with invalid type: %v", err)
			}
		})
	}
}

func TestIOSBootFailureDoesNotWaitForReadiness(t *testing.T) {
	root := backendTestEnv(t)
	backendTestTool(t, filepath.Join(root, "bin", "xcrun"), `if [ "$2" = boot ]; then echo 'runtime unavailable' >&2; exit 1; fi
: > "$HOME/status"`)
	err := bootDeviceContext(t.Context(), Device{Kind: "ios", NativeID: "SIM"}, nil, time.Now().Add(time.Second))
	if err == nil || !strings.Contains(err.Error(), "runtime unavailable") {
		t.Fatalf("boot result: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "status")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("readiness attempted after failure: %v", err)
	}
}

func TestFakeSDKPreservesDamagedInventoryOnCreate(t *testing.T) {
	root := backendTestEnv(t)
	path := filepath.Join(root, "devices.json")
	t.Setenv("DEVLEASE_FAKE_FILE", path)
	req := DeviceRequest{Kind: "ios", Name: "New", Profile: "Phone", OS: "27"}
	if id, err := createDevice(req); id != "" || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing inventory overwritten: %q, %v", id, err)
	}
	for _, source := range []string{`{`, `null`, `{"devices":{}}`} {
		if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
		if id, err := createDevice(req); err == nil || id != "" {
			t.Fatalf("accepted damaged inventory: %q, %v", id, err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != source {
			t.Fatalf("rewrote damaged inventory: %s, %v", got, err)
		}
		if _, err := listDevices(t.Context(), "ios"); err == nil {
			t.Fatalf("damaged inventory treated as empty: %s", source)
		}
	}
}

func TestFakeSDKUncertainRuntimeCannotAuthorizeAnAssignment(t *testing.T) {
	root := backendTestEnv(t)
	path := filepath.Join(root, ".fixture")
	t.Setenv("DEVLEASE_FAKE_FILE", path)
	d := Device{Kind: "android", NativeID: "Pixel", Port: 5554}
	if err := os.Mkdir(filepath.Join(root, "blocked"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ data, diagnostic string }{
		{`{"devices":[{"kind":"android","native_id":"Pixel","running_port":"invalid"}]}`, "running port"},
		{`{"devices":[],"runtime_error":"adb stopped"}`, "adb stopped"},
		{`{"devices":[],"operations":{"verify_assignment":{"error":"wrong AVD"}}}`, "wrong AVD"},
		{`{"devices":[],"operations":{"verify_assignment":{"started_file":"blocked"}}}`, "blocked"},
	} {
		if err := os.WriteFile(path, []byte(tc.data), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := verifyAssignmentContext(t.Context(), d); err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
			t.Fatalf("%s: %v", tc.data, err)
		}
	}
}
