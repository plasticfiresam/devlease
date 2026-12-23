package devlease

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func backendTestEnv(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("DEVLEASE_FAKE_FILE", "")
	t.Setenv("DEVLEASE_DIR", filepath.Join(root, "state"))
	if err := os.MkdirAll(filepath.Join(root, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANDROID_HOME", filepath.Join(root, "sdk"))
	t.Setenv("ANDROID_SDK_ROOT", filepath.Join(root, "other-sdk"))
	t.Setenv("ANDROID_AVD_HOME", filepath.Join(root, "avds"))
	t.Setenv("PATH", filepath.Join(root, "bin"))
	return root
}

func backendTestTool(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestBackendIOSInventoryAndReadiness(t *testing.T) {
	root := backendTestEnv(t)
	log := filepath.Join(root, "commands")
	t.Setenv("BACKEND_LOG", log)
	backendTestTool(t, filepath.Join(root, "bin", "xcrun"), `printf '%s\n' "$*" >> "$BACKEND_LOG"
case "$2" in
 list) printf '%s\n' '{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-18-2":[{"udid":"PHONE","name":"iPhone","state":"Booted"},{"udid":"PAD","name":"iPad Pro","state":"Booting"}],"com.apple.CoreSimulator.SimRuntime.tvOS-18-2":[{"udid":"TV","name":"TV","state":"Booted"}]}}' ;;
 boot) echo 'Unable to boot device in current state: Booted' >&2; exit 1 ;;
esac`)
	inventory, err := listDevices(context.Background(), "ios")
	if err != nil {
		t.Fatal(err)
	}
	if len(inventory) != 2 || inventory[0].Kind != "ios" || inventory[0].OS != "18.2" || inventory[1].Profile != "tablet" {
		t.Fatalf("inventory: %#v", inventory)
	}
	observed, err := observeDevices("ios", inventory)
	want := map[string]runtimeObservation{"PHONE": power("running", 0, ""), "PAD": power("unknown", 0, "")}
	if err != nil || !reflect.DeepEqual(observed, want) {
		t.Fatalf("runtime: %#v, %v", observed, err)
	}
	if err := bootDeviceContext(context.Background(), Device{Kind: "ios", NativeID: "PHONE"}, nil, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(contents), "simctl bootstatus PHONE -b") {
		t.Fatalf("missing readiness wait: %s", contents)
	}
}

func TestBackendAndroidInventoryAndRuntime(t *testing.T) {
	root := backendTestEnv(t)
	for _, name := range []string{"Pixel", "Pixel_C", "Other"} {
		path := filepath.Join(root, "avds", name+".ini")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		config := filepath.Join(root, "avds", name+".avd", "config.ini")
		if err := os.MkdirAll(filepath.Dir(config), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(config, []byte("image.sysdir.1=system-images/android-35/google_apis/arm64-v8a/\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "avds", "Pixel_C.avd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "avds", "Pixel_C.avd", "config.ini"), []byte("image.sysdir.1=system-images/android-35/google_apis/arm64-v8a/\nhw.device.name=pixel_c\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	backendTestTool(t, filepath.Join(root, "sdk", "platform-tools", "adb"), `if [ "$1" = devices ]; then
 printf 'List of devices attached\nemulator-5566\tdevice\nemulator-5558\toffline\nphysical\tdevice\nemulator-5570\tdevice\n'
elif [ "$2" = emulator-5566 ]; then printf 'Pixel\nOK\n'
else echo 'console unavailable' >&2; exit 1
fi`)
	inventory, err := listDevices(context.Background(), "android")
	if err != nil {
		t.Fatal(err)
	}
	if len(inventory) != 3 || inventory[2].Kind != "android" || inventory[2].Profile != "tablet" || inventory[2].OS != "35" {
		t.Fatalf("inventory: %#v", inventory)
	}
	observed, err := observeDevices("android", inventory)
	want := map[string]runtimeObservation{
		"Pixel":   power("running", 5566, ""),
		"Pixel_C": power("unknown", 0, "Offline or unidentified emulator"),
		"Other":   power("unknown", 0, "Offline or unidentified emulator"),
	}
	if err != nil || !reflect.DeepEqual(observed, want) {
		t.Fatalf("runtime: %#v, %v", observed, err)
	}
}

func TestBackendAndroidInventoryImageIndentation(t *testing.T) {
	root := backendTestEnv(t)
	avds := filepath.Join(root, "avds")
	config := filepath.Join(avds, "Pixel.avd", "config.ini")
	if err := os.MkdirAll(filepath.Dir(config), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(avds, "Pixel.ini"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, indent := range []string{"", " ", "\t", " \t"} {
		t.Run(indent, func(t *testing.T) {
			if err := os.WriteFile(config, []byte(indent+"image.sysdir.1 = system-images/android-35/google_apis/arm64-v8a/\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			devices, err := listDevices(context.Background(), "android")
			if err != nil || len(devices) != 1 || devices[0].OS != "35" {
				t.Fatalf("indented image metadata: %#v, %v", devices, err)
			}
		})
	}
}

func TestBackendAndroidAVDNamedOK(t *testing.T) {
	root := backendTestEnv(t)
	backendTestTool(t, filepath.Join(root, "sdk", "platform-tools", "adb"), `if [ "$4" = avd ]; then printf '%s' "$BACKEND_AVD_RESPONSE"; else echo 1; fi`)
	d := Device{Kind: "android", NativeID: "OK", Port: 5554}
	for _, test := range []struct {
		name     string
		response string
		valid    bool
	}{
		{name: "name-and-acknowledgement", response: "OK\nOK\n", valid: true},
		{name: "acknowledgement-only", response: "OK\n"},
		{name: "acknowledgement-without-newline", response: "OK"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("BACKEND_AVD_RESPONSE", test.response)
			err := bootDeviceContext(context.Background(), d, nil, time.Now().Add(time.Second))
			if test.valid {
				if err != nil {
					t.Fatalf("AVD named OK rejected: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "returned no AVD name") {
				t.Fatalf("bare acknowledgement accepted as an AVD name: %v", err)
			}
		})
	}
}

func TestBackendAndroidRejectsForeignAVD(t *testing.T) {
	root := backendTestEnv(t)
	marker := filepath.Join(root, "killed")
	t.Setenv("BACKEND_MARKER", marker)
	backendTestTool(t, filepath.Join(root, "sdk", "platform-tools", "adb"), `if [ "$4" = avd ]; then printf 'Other_AVD\nOK\n'; elif [ "$4" = kill ]; then printf x > "$BACKEND_MARKER"; else echo 1; fi`)
	d := Device{Kind: "android", NativeID: "Pixel", Port: 5554, ID: 1}
	for _, run := range []func() error{
		func() error { return bootDeviceContext(context.Background(), d, nil, time.Now().Add(time.Second)) },
		func() error { return shutdownDevice(d, nil, time.Now().Add(time.Second)) },
		func() error { return verifyAssignmentContext(context.Background(), d) },
	} {
		err := run()
		if err == nil || !strings.Contains(err.Error(), "expected AVD Pixel, got Other_AVD") {
			t.Fatalf("foreign AVD: %v", err)
		}
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("foreign emulator killed: %v", err)
	}
}

func TestBackendAndroidReadyBootDoesNotStartEmulator(t *testing.T) {
	root := backendTestEnv(t)
	backendTestTool(t, filepath.Join(root, "sdk", "platform-tools", "adb"), `if [ "$4" = avd ]; then printf 'Pixel\nOK\n'; else echo 1; fi`)
	if err := bootDeviceContext(context.Background(), Device{Kind: "android", NativeID: "Pixel", Port: 5554}, nil, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
}

func TestBackendAndroidShutdownConfirmsExactAbsence(t *testing.T) {
	root := backendTestEnv(t)
	backendTestTool(t, filepath.Join(root, "sdk", "platform-tools", "adb"), `case "$3" in
 emu) if [ "$4" = avd ] && [ "$BACKEND_REFUSED" != 1 ]; then echo Pixel; else echo 'error: could not connect to TCP port 5554: Connection refused' >&2; exit 1; fi ;;
 get-state) printf '%s\n' "$BACKEND_STATE" >&2; exit 1 ;;
esac`)
	d := Device{Kind: "android", NativeID: "Pixel", Port: 5554}
	for _, state := range []string{"error: device offline", "error: device 'emulator-9998' not found", "error: device 'emulator-5554' not found"} {
		t.Setenv("BACKEND_STATE", state)
		for _, refused := range []string{"0", "1"} {
			t.Setenv("BACKEND_REFUSED", refused)
			err := shutdownDevice(d, nil, time.Now().Add(time.Second))
			if (err == nil) != (state == "error: device 'emulator-5554' not found") {
				t.Fatalf("state=%s refused=%s: %v", state, refused, err)
			}
		}
	}
}

func TestBackendAndroidShutdownWaitsForOfflineTransportToDisappear(t *testing.T) {
	root := backendTestEnv(t)
	backendTestTool(t, filepath.Join(root, "sdk", "platform-tools", "adb"), `case "$3 $4" in
 "emu avd") echo Pixel ;;
 "emu kill") echo OK ;;
 "get-state ")
   if [ -z "$BACKEND_FINAL_SERIAL" ] || [ ! -e "$OFFLINE_SEEN" ]; then
     : > "$OFFLINE_SEEN"
     echo 'error: device offline' >&2
   else
     echo "error: device '$BACKEND_FINAL_SERIAL' not found" >&2
   fi
   exit 1 ;;
 *) exit 99 ;;
esac`)
	d := Device{Kind: "android", NativeID: "Pixel", Port: 5554}
	for _, final := range []string{"emulator-5554", "emulator-9998", ""} {
		t.Run("final="+final, func(t *testing.T) {
			t.Setenv("OFFLINE_SEEN", filepath.Join(t.TempDir(), "offline"))
			t.Setenv("BACKEND_FINAL_SERIAL", final)
			err := shutdownDevice(d, nil, time.Now().Add(time.Second))
			switch final {
			case "emulator-5554":
				if err != nil {
					t.Fatalf("transient offline state interrupted shutdown: %v", err)
				}
			case "":
				if err == nil || !strings.Contains(err.Error(), "did not shut down within") {
					t.Fatalf("permanent offline state must exhaust the cleanup budget: %v", err)
				}
			default:
				if err == nil || !strings.Contains(err.Error(), final) {
					t.Fatalf("accepted disappearance of a different serial: %v", err)
				}
			}
		})
	}
}

func TestBackendAndroidKillAcknowledgementIsNotExit(t *testing.T) {
	root := backendTestEnv(t)
	backendTestTool(t, filepath.Join(root, "sdk", "platform-tools", "adb"), `if [ "$4" = avd ]; then echo Pixel; elif [ "$3" = get-state ]; then echo device; fi`)
	err := shutdownDevice(Device{Kind: "android", NativeID: "Pixel", Port: 5554}, nil, time.Now().Add(80*time.Millisecond))
	if err == nil || !strings.Contains(err.Error(), "did not shut down within") {
		t.Fatalf("shutdown acknowledged too early: %v", err)
	}
}

func TestBackendAndroidIdlePortsFailClosed(t *testing.T) {
	root := backendTestEnv(t)
	adb := filepath.Join(root, "sdk", "platform-tools", "adb")
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// Deferred fixture cleanup is best effort; lifetime assertions close explicitly.
	defer func() { _ = listener.Close() }()
	port := listener.Addr().(*net.TCPAddr).Port
	backendTestTool(t, adb, `printf 'List of devices attached\nemulator-5554\toffline\n'`)
	idle := idlePorts(context.Background(), []int{5554, port - 1, port})
	if idle[5554] || idle[port-1] || idle[port] {
		t.Fatalf("occupied pair marked idle: %#v", idle)
	}
	backendTestTool(t, adb, `echo 'daemon failed'; exit 0`)
	if got := idlePorts(context.Background(), []int{5556}); len(got) != 0 {
		t.Fatalf("unconfirmed listing marked idle: %#v", got)
	}
}

func TestBackendAndroidIdlePortsCancellation(t *testing.T) {
	root := backendTestEnv(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVLEASE_BACKEND_HELPER", "1")
	t.Setenv("BACKEND_TEST_BINARY", executable)
	backendTestTool(t, filepath.Join(root, "sdk", "platform-tools", "adb"), `exec "$BACKEND_TEST_BINARY" -test.run=^TestBackendCommandHelper$ -- wait`)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	idle := idlePorts(ctx, []int{5554})
	if len(idle) != 0 || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("canceled discovery did not fail closed: %#v, %v", idle, ctx.Err())
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("discovery ignored caller deadline for %s", elapsed)
	}
}

func TestBackendAndroidMissingImageGuidance(t *testing.T) {
	root := backendTestEnv(t)
	for _, image := range []string{"android-36/default/x86_64", "android-36/google_apis_ps16k/arm64-v8a", "android-35/other/arm64-v8a"} {
		if err := os.MkdirAll(filepath.Join(root, "sdk", "system-images", image), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_, err := createDevice(DeviceRequest{Kind: "android", Name: "New", Profile: "pixel_7", OS: "36"})
	if err == nil {
		t.Fatal("missing image accepted")
	}
	for _, want := range []string{"--image 'system-images;android-36;default;x86_64'", "--image 'system-images;android-36;google_apis_ps16k;arm64-v8a'"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("missing %s: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "android-35") || strings.Contains(err.Error(), "sdkmanager") {
		t.Fatalf("irrelevant guidance: %v", err)
	}
	_, err = createDevice(DeviceRequest{Kind: "android", Name: "New", Profile: "pixel_7", OS: "99"})
	if err == nil || !strings.Contains(err.Error(), "sdkmanager") {
		t.Fatalf("installation guidance: %v", err)
	}
}

func TestBackendAndroidExplicitImageCreation(t *testing.T) {
	root := backendTestEnv(t)
	image := "system-images;android-36;google_apis_ps16k;arm64-v8a"
	if err := os.MkdirAll(filepath.Join(root, "sdk", filepath.FromSlash(strings.ReplaceAll(image, ";", "/"))), 0o755); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(root, "args")
	t.Setenv("BACKEND_ARGS", output)
	backendTestTool(t, filepath.Join(root, "sdk", "cmdline-tools", "latest", "bin", "avdmanager"), `printf '%s\n' "$@" > "$BACKEND_ARGS"
read answer
[ "$answer" = no ]`)
	id, err := createDevice(DeviceRequest{Kind: "android", Name: "New", Profile: "pixel_7", OS: "36", Image: image})
	if err != nil || id != "New" {
		t.Fatalf("create: %q, %v", id, err)
	}
	args, err := os.ReadFile(output)
	if err != nil || !strings.Contains(string(args), "-k\n"+image+"\n-d\npixel_7\n") {
		t.Fatalf("args: %s, %v", args, err)
	}
}

func TestBackendFakeReplayAndCreate(t *testing.T) {
	backendTestEnv(t)
	path := filepath.Join(t.TempDir(), "devices.json")
	t.Setenv("DEVLEASE_FAKE_FILE", path)
	fixture := `{"devices":[{"kind":"ios","native_id":"PHONE","booted":true,"fixture_metadata":"keep"},{"kind":"android","native_id":"Pixel","port":5554}],"busy_ports":[5556],"fixture_extension":{"keep":true}}`
	if err := os.WriteFile(path, []byte(fixture), 0o644); err != nil {
		t.Fatal(err)
	}
	d := Device{Kind: "android", NativeID: "Pixel", Port: 5554}
	if err := bootDeviceContext(context.Background(), d, nil, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	inventory, err := listDevices(context.Background(), "android")
	if err != nil {
		t.Fatal(err)
	}
	observed, err := observeDevices("android", inventory)
	if err != nil || !reflect.DeepEqual(observed, map[string]runtimeObservation{"Pixel": power("running", 5554, "")}) {
		t.Fatalf("runtime: %#v, %v", observed, err)
	}
	if err := shutdownDevice(d, nil, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	observed, err = observeDevices("android", inventory)
	if err != nil || !reflect.DeepEqual(observed, map[string]runtimeObservation{"Pixel": power("off", 0, "")}) {
		t.Fatalf("shutdown replay: %#v, %v", observed, err)
	}
	if idle := idlePorts(context.Background(), []int{5554, 5556}); !idle[5554] || idle[5556] {
		t.Fatalf("idle: %#v", idle)
	}
	if _, err := createDevice(DeviceRequest{Kind: "android", Name: "Broken", Profile: "unavailable", OS: "99"}); err == nil {
		t.Fatal("unavailable image accepted")
	}
	if _, err := createDevice(DeviceRequest{Kind: "ios", Name: "New iPad", Profile: "iPad", OS: "27"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		Devices   []Row           `json:"devices"`
		Extension map[string]bool `json:"fixture_extension"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	if len(data.Devices) != 3 || data.Devices[2].S("profile") != "tablet" {
		t.Fatalf("created: %#v", data.Devices)
	}
	if !data.Extension["keep"] || data.Devices[0].S("fixture_metadata") != "keep" {
		t.Fatalf("creation discarded existing fixture metadata: %#v", data)
	}
}

func backendTestStartup(t *testing.T, ready bool) (Device, *os.File, *net.TCPListener) {
	t.Helper()
	root := backendTestEnv(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	if err := listener.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVLEASE_BACKEND_HELPER", "1")
	t.Setenv("BACKEND_TEST_BINARY", executable)
	t.Setenv("BACKEND_EMULATOR_ADDR", listener.Addr().String())
	t.Setenv("BACKEND_READY", filepath.Join(root, "ready"))
	t.Setenv("BACKEND_REPORT_READY", "0")
	if ready {
		t.Setenv("BACKEND_REPORT_READY", "1")
	}
	backendTestTool(t, filepath.Join(root, "sdk", "emulator", "emulator"), `exec "$BACKEND_TEST_BINARY" -test.run=^TestBackendCommandHelper$ -- emulator`)
	backendTestTool(t, filepath.Join(root, "sdk", "platform-tools", "adb"), `if [ "$4" = avd ]; then printf 'Pixel\nOK\n'; elif [ -f "$BACKEND_READY" ]; then echo 1; else echo 0; fi`)
	lock, err := os.Create(filepath.Join(root, "device.lock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	return Device{Kind: "android", NativeID: "Pixel", Port: 5554, ID: 1}, lock, listener
}

func TestBackendAndroidStartupStopsOnTimeoutOrCancellation(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		name := "timeout"
		if canceled {
			name = "cancellation"
		}
		t.Run(name, func(t *testing.T) {
			d, lock, listener := backendTestStartup(t, false)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			budget := 2 * time.Second
			if canceled {
				budget = 5 * time.Second
			}
			done := make(chan error, 1)
			go func() { done <- bootDeviceContext(ctx, d, lock, time.Now().Add(budget)) }()
			conn, err := listener.AcceptTCP()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			if canceled {
				cancel()
			}
			select {
			case err := <-done:
				if canceled {
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("cancellation: %v", err)
					}
				} else if err == nil || !strings.Contains(err.Error(), "emulator-5554") {
					t.Fatalf("boot timeout: %v", err)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("startup did not stop")
			}
			if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			var byte [1]byte
			if _, err := conn.Read(byte[:]); err == nil {
				t.Fatal("startup fixture survived cleanup")
			} else {
				var timeout net.Error
				if errors.As(err, &timeout) && timeout.Timeout() {
					t.Fatalf("startup fixture still owns connection: %v", err)
				}
			}
		})
	}
}

func TestBackendAndroidReadyHandoffPreservesEmulatorWithoutLock(t *testing.T) {
	for _, withLock := range []bool{false, true} {
		name := "without-lock"
		if withLock {
			name = "with-lock"
		}
		t.Run(name, func(t *testing.T) {
			d, lock, listener := backendTestStartup(t, true)
			startupLock := lock
			if !withLock {
				startupLock = nil
			}
			done := make(chan error, 1)
			go func() { done <- bootDeviceContext(context.Background(), d, startupLock, time.Now().Add(3*time.Second)) }()
			conn, err := listener.AcceptTCP()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("ready emulator was not handed off")
			}
			if err := lock.Close(); err != nil {
				t.Fatal(err)
			}
			contender, err := os.OpenFile(lock.Name(), os.O_RDWR, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = contender.Close() }()
			if err := unix.Flock(int(contender.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
				t.Fatalf("detached emulator retained device lock: %v", err)
			}
			if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Write([]byte("Q")); err != nil {
				t.Fatalf("detached emulator did not survive: %v", err)
			}
			var reply [1]byte
			if _, err := conn.Read(reply[:]); err != nil || reply[0] != 'Q' {
				t.Fatalf("detached emulator did not acknowledge: %q, %v", reply, err)
			}
		})
	}
}

func TestBackendAndroidReadyEmulatorExitBeforeHandoff(t *testing.T) {
	d, lock, listener := backendTestStartup(t, true)
	verification, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = verification.Close() }()
	if err := verification.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BACKEND_AVD_ADDR", verification.Addr().String())
	backendTestTool(t, filepath.Join(os.Getenv("ANDROID_HOME"), "platform-tools", "adb"), `if [ "$4" = avd ]; then
 exec "$BACKEND_TEST_BINARY" -test.run=^TestBackendCommandHelper$ -- avd-after-exit
elif [ -f "$BACKEND_READY" ]; then echo 1
else echo 0
fi`)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var bootErr error
	go func() {
		bootErr = bootDeviceContext(ctx, d, lock, time.Now().Add(5*time.Second))
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("startup did not stop after fixture cleanup")
		}
	})
	emulator, err := listener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = emulator.Close() }()
	if err := emulator.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	avd, err := verification.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = avd.Close() }()
	if err := avd.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	records, err := ownedGroups(d.ID)
	if err != nil || len(records) != 1 {
		t.Fatalf("startup ownership: %v, %v", records, err)
	}
	record, err := readOwnedRecord(records[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := emulator.Write([]byte("Q")); err != nil {
		t.Fatal(err)
	}
	// Keep the final identity response blocked until the observer has exited
	// normally. The boot path can then succeed only if it mistakes exit zero
	// for an acknowledged handoff; no polling or scheduler timing is involved.
	exited := make(chan error, 1)
	go func() {
		_, err := waitOwnedExit(record.PGID)
		exited <- err
	}()
	select {
	case err := <-exited:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("startup observer did not exit after its emulator")
	}
	if _, err := avd.Write([]byte("Q")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		if bootErr == nil || !strings.Contains(bootErr.Error(), "startup observer exited before boot handoff") {
			t.Fatalf("exited emulator was handed off: %v", bootErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("startup did not finish after the identity response")
	}
}

func TestBackendTimedOutCommandDescendantRetainsAllLocks(t *testing.T) {
	root := backendTestEnv(t)
	t.Setenv("DEVLEASE_BACKEND_HELPER", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	// Deferred fixture cleanup is best effort; lifetime assertions close explicitly.
	defer func() { _ = listener.Close() }()
	if err := listener.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BACKEND_EMULATOR_ADDR", listener.Addr().String())
	locks := make([]*os.File, 0, 2)
	for _, name := range []string{"avd.lock", "port.lock"} {
		lock, err := os.Create(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lock.Close() }()
		if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		locks = append(locks, lock)
	}
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	go func() {
		_, _, err := backendCommand(ctx, []string{executable, "-test.run=^TestBackendCommandHelper$", "--", "spawn-locks"}, "", locks, nil)
		done <- err
	}()
	conn, err := listener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("command did not time out: %v", err)
	}
	contenders := make([]*os.File, 0, 2)
	for _, lock := range locks {
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
		contender, err := os.OpenFile(lock.Name(), os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = contender.Close() }()
		contenders = append(contenders, contender)
		if err := unix.Flock(int(contender.Fd()), unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
			t.Fatalf("orphan dropped %s: %v", lock.Name(), err)
		}
	}
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("Q")); err != nil {
		t.Fatal(err)
	}
	var reply [1]byte
	if _, err := conn.Read(reply[:]); err != nil || reply[0] != 'Q' {
		t.Fatalf("orphan cleanup: %q, %v", reply, err)
	}
	for _, contender := range contenders {
		if err := unix.Flock(int(contender.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			t.Fatalf("finished orphan retained %s: %v", contender.Name(), err)
		}
	}
}

func TestBackendCommandCancellationAndInheritedLock(t *testing.T) {
	root := backendTestEnv(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVLEASE_BACKEND_HELPER", "1")
	lock, err := os.Create(filepath.Join(root, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	out, absent, err := backendCommand(context.Background(), []string{executable, "-test.run=^TestBackendCommandHelper$", "--", "lock"}, "", []*os.File{lock}, nil)
	if err != nil || absent || out != "inherited" {
		t.Fatalf("inherited lock: %q %v %v", out, absent, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, _, err = backendCommand(ctx, []string{executable, "-test.run=^TestBackendCommandHelper$", "--", "wait"}, "", nil, nil)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("timeout: %v", err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	if err := bootDeviceContext(ctx, Device{Kind: "ios", NativeID: "PHONE"}, nil, time.Now().Add(time.Second)); !errors.Is(err, context.Canceled) {
		t.Fatalf("boot cancellation: %v", err)
	}
}

func TestBackendAndroidRepeatedAVDsAreUnknown(t *testing.T) {
	root := backendTestEnv(t)
	backendTestTool(t, filepath.Join(root, "sdk", "platform-tools", "adb"), `if [ "$1" = devices ]; then
 printf 'List of devices attached\nemulator-5554\tdevice\nemulator-5556\tdevice\nemulator-5558\tdevice\n'
elif [ "$2" = emulator-5558 ]; then printf 'Other\nOK\n'
else printf 'Pixel\nOK\n'
fi`)
	inventory := []Device{{Kind: "android", NativeID: "Pixel"}, {Kind: "android", NativeID: "Other"}}
	observed, err := observeDevices("android", inventory)
	if err != nil {
		t.Fatal(err)
	}
	if observed["Pixel"].State != "unknown" || observed["Pixel"].Error == nil ||
		!strings.Contains(*observed["Pixel"].Error, "Multiple emulators") {
		t.Fatalf("duplicate identity is actionable: %#v", observed)
	}
	if !reflect.DeepEqual(observed["Other"], power("running", 5558, "")) {
		t.Fatalf("duplicate obscured a unique AVD: %#v", observed)
	}
}

func TestBackendAndroidUncertainRuntimeNeverMeansOff(t *testing.T) {
	for _, test := range []struct {
		name      string
		transport string
		emptyName bool
	}{
		{name: "offline", transport: "offline"},
		{name: "unauthorized", transport: "unauthorized"},
		{name: "unreachable-console", transport: "device"},
		{name: "empty-identity", transport: "device", emptyName: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := backendTestEnv(t)
			t.Setenv("BACKEND_TRANSPORT", test.transport)
			t.Setenv("BACKEND_EMPTY_NAME", "0")
			if test.emptyName {
				t.Setenv("BACKEND_EMPTY_NAME", "1")
			}
			backendTestTool(t, filepath.Join(root, "sdk", "platform-tools", "adb"), `if [ "$1" = devices ]; then
 printf 'List of devices attached\nemulator-5554\t%s\n' "$BACKEND_TRANSPORT"
elif [ "$BACKEND_EMPTY_NAME" = 1 ]; then printf '\nOK\n'
else echo 'console unavailable' >&2; exit 1
fi`)
			observed, err := observeDevices("android", []Device{{Kind: "android", NativeID: "Pixel"}})
			if err != nil || !reflect.DeepEqual(observed["Pixel"], power("unknown", 0, "Offline or unidentified emulator")) {
				t.Fatalf("uncertain transport treated as off: %#v, %v", observed, err)
			}
		})
	}
}

func TestBackendAndroidRuntimeRejectsBadListing(t *testing.T) {
	root := backendTestEnv(t)
	backendTestTool(t, filepath.Join(root, "sdk", "platform-tools", "adb"), `echo 'daemon failed'`)
	if _, err := observeDevices("android", []Device{{NativeID: "Pixel"}}); err == nil {
		t.Fatal("bad device listing accepted as proof of power off")
	}
}

func TestBackendAndroidRuntimeConfirmedAbsence(t *testing.T) {
	root := backendTestEnv(t)
	backendTestTool(t, filepath.Join(root, "sdk", "platform-tools", "adb"), `printf 'List of devices attached\nphysical\tdevice\n'`)
	observed, err := observeDevices("android", []Device{{NativeID: "Pixel"}})
	if err != nil || !reflect.DeepEqual(observed, map[string]runtimeObservation{"Pixel": power("off", 0, "")}) {
		t.Fatalf("confirmed absence: %#v, %v", observed, err)
	}
}

func TestBackendFakeRuntimePortsAndAssignment(t *testing.T) {
	root := backendTestEnv(t)
	path := filepath.Join(root, "devices.json")
	t.Setenv("DEVLEASE_FAKE_FILE", path)
	fixture := `{"devices":[{"kind":"android","native_id":"Pixel","booted":true,"port":5554,"running_port":5566},{"kind":"android","native_id":"Unidentified","booted":true},{"kind":"android","native_id":"Stopped","runtime_state":"unknown"}],"busy_ports":[5554,5566]}`
	if err := os.WriteFile(path, []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	inventory, err := listDevices(context.Background(), "android")
	if err != nil {
		t.Fatal(err)
	}
	observed, err := observeDevices("android", inventory)
	want := map[string]runtimeObservation{
		"Pixel":        power("running", 5566, ""),
		"Unidentified": power("unknown", 0, ""),
		"Stopped":      power("unknown", 0, ""),
	}
	if err != nil || !reflect.DeepEqual(observed, want) {
		t.Fatalf("fixture runtime: %#v, %v", observed, err)
	}
	d := Device{Kind: "android", NativeID: "Pixel", Port: 5566}
	if err := verifyAssignmentContext(context.Background(), d); err != nil {
		t.Fatalf("own busy port rejected: %v", err)
	}
	d.Port = 5554
	if err := verifyAssignmentContext(context.Background(), d); err == nil {
		t.Fatal("foreign busy port accepted")
	}
	d.Port = 5570
	if err := bootDeviceContext(context.Background(), d, nil, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	observed, err = observeDevices("android", inventory)
	if err != nil || !reflect.DeepEqual(observed["Pixel"], power("running", 5570, "")) {
		t.Fatalf("boot did not persist actual runtime port: %#v, %v", observed, err)
	}
	if err := shutdownDevice(d, nil, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	observed, err = observeDevices("android", inventory)
	if err != nil || !reflect.DeepEqual(observed["Pixel"], power("off", 0, "")) {
		t.Fatalf("shutdown did not override manual boot: %#v, %v", observed, err)
	}
}

func TestBackendFakeRuntimeReplayIsScopedAndUsesLatestPort(t *testing.T) {
	root := backendTestEnv(t)
	path := filepath.Join(root, "devices.json")
	t.Setenv("DEVLEASE_FAKE_FILE", path)
	fixture := `{"devices":[{"kind":"ios","native_id":"Shared"},{"kind":"android","native_id":"Shared","booted":true,"port":5554},{"kind":"android","native_id":"NoPort","booted":true,"port":5558,"running_port":null}]}`
	if err := os.WriteFile(path, []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "devices.runtime"), []byte("[\"android\",\"Shared\",5566]\n[\"ios\",\"Shared\",null]\n[\"android\",\"Shared\",5570]\n[\"android\",\"Removed\",5572]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inventory, err := listDevices(context.Background(), "android")
	if err != nil {
		t.Fatal(err)
	}
	observed, err := observeDevices("android", inventory)
	want := map[string]runtimeObservation{"Shared": power("running", 5570, ""), "NoPort": power("unknown", 0, "")}
	if err != nil || !reflect.DeepEqual(observed, want) {
		t.Fatalf("runtime replay: %#v, %v", observed, err)
	}
	d := Device{Kind: "ios", NativeID: "Shared", Port: 5554}
	if err := bootDeviceContext(context.Background(), d, nil, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	iosInventory, err := listDevices(context.Background(), "ios")
	if err != nil {
		t.Fatal(err)
	}
	observed, err = observeDevices("ios", iosInventory)
	if err != nil || !reflect.DeepEqual(observed, map[string]runtimeObservation{"Shared": power("running", 0, "")}) {
		t.Fatalf("iOS runtime acquired an Android port: %#v, %v", observed, err)
	}
	observed, err = observeDevices("android", inventory)
	if err != nil || !reflect.DeepEqual(observed, want) {
		t.Fatalf("iOS runtime record replaced Android port: %#v, %v", observed, err)
	}
}

func TestBackendFakeRuntimeRejectsMalformedSidecar(t *testing.T) {
	root := backendTestEnv(t)
	path := filepath.Join(root, "devices.json")
	t.Setenv("DEVLEASE_FAKE_FILE", path)
	if err := os.WriteFile(path, []byte(`{"devices":[{"kind":"android","native_id":"Pixel"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, record := range []string{"not JSON\n", `["android","Pixel"]`, `["android","Pixel","bad-port"]`} {
		if err := os.WriteFile(filepath.Join(root, "devices.runtime"), []byte(record), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := observeDevices("android", []Device{{NativeID: "Pixel"}}); err == nil {
			t.Fatalf("malformed runtime sidecar accepted: %s", record)
		}
	}
}

func TestBackendFakeRuntimeErrorsDoNotChangePower(t *testing.T) {
	root := backendTestEnv(t)
	path := filepath.Join(root, "devices.json")
	t.Setenv("DEVLEASE_FAKE_FILE", path)
	for _, action := range []string{"boot", "shutdown", "runtime"} {
		t.Run(action, func(t *testing.T) {
			fixture := `{"devices":[{"kind":"android","native_id":"Pixel","port":5554}],"` + action + `_error":"injected ` + action + ` failure"}`
			if err := os.WriteFile(path, []byte(fixture), 0o600); err != nil {
				t.Fatal(err)
			}
			d := Device{Kind: "android", NativeID: "Pixel", Port: 5554}
			var err error
			switch action {
			case "boot":
				err = bootDeviceContext(context.Background(), d, nil, time.Now().Add(time.Second))
			case "shutdown":
				err = shutdownDevice(d, nil, time.Now().Add(time.Second))
			case "runtime":
				_, err = observeDevices("android", []Device{d})
			}
			if err == nil || !strings.Contains(err.Error(), "injected "+action+" failure") {
				t.Fatalf("fixture failure lost: %v", err)
			}
			for _, suffix := range []string{".log", ".runtime"} {
				if _, err := os.Stat(filepath.Join(root, "devices"+suffix)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("failed operation wrote %s: %v", suffix, err)
				}
			}
		})
	}
}

func TestBackendFakeBootCancellationDoesNotChangePower(t *testing.T) {
	root := backendTestEnv(t)
	path := filepath.Join(root, "devices.json")
	t.Setenv("DEVLEASE_FAKE_FILE", path)
	if err := os.WriteFile(path, []byte(`{"devices":[{"kind":"ios","native_id":"PHONE"}],"operations":{"boot":{"started_file":"started","resume_file":"resume"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := bootDeviceContext(ctx, Device{Kind: "ios", NativeID: "PHONE"}, nil, time.Now().Add(time.Second))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("held fake boot did not cancel: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "started")); err != nil {
		t.Fatalf("operation boundary was not reached: %v", err)
	}
	observed, err := observeDevices("ios", []Device{{Kind: "ios", NativeID: "PHONE"}})
	if err != nil || !reflect.DeepEqual(observed["PHONE"], power("off", 0, "")) {
		t.Fatalf("canceled boot changed power: %#v, %v", observed, err)
	}
}

func TestBackendAssignmentCancellationDuringPortProbe(t *testing.T) {
	root := backendTestEnv(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVLEASE_BACKEND_HELPER", "1")
	t.Setenv("BACKEND_TEST_BINARY", executable)
	backendTestTool(t, filepath.Join(root, "sdk", "platform-tools", "adb"), `exec "$BACKEND_TEST_BINARY" -test.run=^TestBackendCommandHelper$ -- wait`)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	err = verifyAssignmentContext(ctx, Device{Kind: "android", NativeID: "Pixel", Port: 5554})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("port-probe cancellation lost: %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("port probe ignored caller deadline for %s", elapsed)
	}
}

func TestBackendInventorySDKUnavailableClassification(t *testing.T) {
	root := backendTestEnv(t)
	if _, err := listDevices(context.Background(), "ios"); !errors.Is(err, errSDKUnavailable) {
		t.Fatalf("missing SDK classification: %v", err)
	}
	xcrun := filepath.Join(root, "bin", "xcrun")
	backendTestTool(t, xcrun, `echo 'SDK not selected' >&2; exit 1`)
	if _, err := listDevices(context.Background(), "ios"); !errors.Is(err, errSDKUnavailable) {
		t.Fatalf("failed SDK command classification: %v", err)
	}
	backendTestTool(t, xcrun, `echo '{broken'`)
	if _, err := listDevices(context.Background(), "ios"); err == nil || errors.Is(err, errSDKUnavailable) {
		t.Fatalf("malformed inventory hidden as unavailable: %v", err)
	}
}

func TestBackendIOSInventoryRejectsMissingDeviceData(t *testing.T) {
	root := backendTestEnv(t)
	for _, payload := range []string{
		`{}`, `{"devices":null}`, `{"devices":[]}`,
		`{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-18-2":[{"name":"Phone","state":"Booted"}]}}`,
		`{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-18-2":[{"udid":"PHONE","state":"Booted"}]}}`,
		`{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-18-2":null}}`,
	} {
		t.Run(payload, func(t *testing.T) {
			t.Setenv("BACKEND_PAYLOAD", payload)
			backendTestTool(t, filepath.Join(root, "bin", "xcrun"), `printf '%s\n' "$BACKEND_PAYLOAD"`)
			if _, err := listDevices(context.Background(), "ios"); err == nil || errors.Is(err, errSDKUnavailable) {
				t.Fatalf("invalid inventory accepted or hidden: %v", err)
			}
		})
	}
}

func TestBackendIOSRuntimePhases(t *testing.T) {
	root := backendTestEnv(t)
	for _, test := range []struct {
		phase string
		state string
	}{
		{phase: "Booted", state: "running"},
		{phase: "Shutdown", state: "off"},
		{phase: "Booting", state: "unknown"},
		{phase: "Shutting Down", state: "unknown"},
		{phase: "Unrecognized future phase", state: "unknown"},
		{state: "unknown"},
	} {
		t.Run(test.phase, func(t *testing.T) {
			t.Setenv("BACKEND_PHASE", test.phase)
			backendTestTool(t, filepath.Join(root, "bin", "xcrun"), `printf '{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-18-2":[{"udid":"PHONE","name":"Phone","state":"%s"}]}}\n' "$BACKEND_PHASE"`)
			devices, err := listDevices(context.Background(), "ios")
			if err != nil || len(devices) != 1 || devices[0].NativeID != "PHONE" {
				t.Fatalf("inventory: %#v, %v", devices, err)
			}
			observed, err := observeDevices("ios", devices)
			if err != nil || !reflect.DeepEqual(observed, map[string]runtimeObservation{"PHONE": power(test.state, 0, "")}) {
				t.Fatalf("phase %q runtime: %#v, %v", test.phase, observed, err)
			}
		})
	}
}

func TestBackendAndroidInventoryPropagatesConfigErrors(t *testing.T) {
	root := backendTestEnv(t)
	if err := os.MkdirAll(filepath.Join(root, "avds"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "avds", "Pixel.ini"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	checkUnknownOS := func() {
		t.Helper()
		devices, err := listDevices(context.Background(), "android")
		if err != nil || len(devices) != 1 || devices[0].OS != "" || devices[0].NativeID != "Pixel" {
			t.Fatalf("AVD with unknown API level: %#v, %v", devices, err)
		}
	}
	checkUnknownOS()
	config := filepath.Join(root, "avds", "Pixel.avd", "config.ini")
	if err := os.MkdirAll(filepath.Dir(config), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("hw.device.name=pixel\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	checkUnknownOS()
	if err := os.WriteFile(config, []byte{0xff}, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := listDevices(context.Background(), "android"); err == nil || errors.Is(err, errSDKUnavailable) {
		t.Fatalf("invalid config encoding hidden: %v", err)
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(config, config); err != nil {
		t.Fatal(err)
	}
	if _, err := listDevices(context.Background(), "android"); err == nil || errors.Is(err, errSDKUnavailable) {
		t.Fatalf("unreadable config hidden: %v", err)
	}
}

func TestBackendIOSCreationRejectsIncompleteSDKResponses(t *testing.T) {
	root := backendTestEnv(t)
	req := DeviceRequest{Kind: "ios", Name: "New", Profile: "iPhone", OS: "18.2"}
	for _, payload := range []string{
		`{}`, `{"devicetypes":null}`,
		`{"devicetypes":[{"name":"iPhone"}]}`,
	} {
		t.Setenv("BACKEND_PAYLOAD", payload)
		backendTestTool(t, filepath.Join(root, "bin", "xcrun"), `printf '%s\n' "$BACKEND_PAYLOAD"`)
		if _, err := createDevice(req); err == nil {
			t.Fatalf("incomplete device types accepted: %s", payload)
		}
	}
	backendTestTool(t, filepath.Join(root, "bin", "xcrun"), `case "$2" in
 list) echo '{"devicetypes":[{"name":"iPhone","identifier":"phone-type"}]}' ;;
 create) exit 0 ;;
esac`)
	if _, err := createDevice(req); err == nil {
		t.Fatal("empty created simulator identifier accepted")
	}
}

func TestBackendCommandHelper(t *testing.T) {
	if os.Getenv("DEVLEASE_BACKEND_HELPER") != "1" {
		return
	}
	switch os.Args[len(os.Args)-1] {
	case "lock":
		file := os.NewFile(3, "inherited-lock")
		if file == nil {
			os.Exit(3)
		}
		if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			os.Exit(4)
		}
		if _, err := os.Stdout.WriteString("inherited"); err != nil {
			os.Exit(10)
		}
		os.Exit(0)
	case "wait":
		time.Sleep(10 * time.Second)
		os.Exit(0)
	case "spawn-locks":
		executable, err := os.Executable()
		if err != nil {
			os.Exit(7)
		}
		child := exec.Command(executable, "-test.run=^TestBackendCommandHelper$", "--", "hold-locks")
		child.ExtraFiles = []*os.File{os.NewFile(3, "avd-lock"), os.NewFile(4, "port-lock")}
		if err := child.Start(); err != nil {
			os.Exit(8)
		}
		time.Sleep(10 * time.Second)
		os.Exit(0)
	case "hold-locks":
		conn, err := net.Dial("tcp4", os.Getenv("BACKEND_EMULATOR_ADDR"))
		if err != nil {
			os.Exit(9)
		}
		if err := conn.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
			os.Exit(11)
		}
		var command [1]byte
		if _, err := conn.Read(command[:]); err != nil {
			os.Exit(12)
		}
		if err := unix.Close(3); err != nil {
			os.Exit(13)
		}
		if err := unix.Close(4); err != nil {
			os.Exit(14)
		}
		if _, err := conn.Write(command[:]); err != nil {
			os.Exit(15)
		}
		if err := conn.Close(); err != nil {
			os.Exit(16)
		}
		os.Exit(0)
	case "avd-after-exit":
		conn, err := net.Dial("tcp4", os.Getenv("BACKEND_AVD_ADDR"))
		if err != nil {
			os.Exit(19)
		}
		if err := conn.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
			os.Exit(20)
		}
		var command [1]byte
		if _, err := conn.Read(command[:]); err != nil {
			os.Exit(21)
		}
		if err := conn.Close(); err != nil {
			os.Exit(22)
		}
		if _, err := os.Stdout.WriteString("Pixel\nOK\n"); err != nil {
			os.Exit(23)
		}
		os.Exit(0)
	case "emulator":
		if os.Getenv("BACKEND_REPORT_READY") == "1" {
			if err := os.WriteFile(os.Getenv("BACKEND_READY"), []byte("ready"), 0o600); err != nil {
				os.Exit(5)
			}
		}
		conn, err := net.Dial("tcp4", os.Getenv("BACKEND_EMULATOR_ADDR"))
		if err != nil {
			os.Exit(6)
		}
		var command [1]byte
		if _, err := conn.Read(command[:]); err == nil {
			if _, err := conn.Write(command[:]); err != nil {
				os.Exit(17)
			}
		}
		if err := conn.Close(); err != nil {
			os.Exit(18)
		}
		os.Exit(0)
	}
	os.Exit(2)
}
