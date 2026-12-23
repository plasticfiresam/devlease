package devlease

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInputFormatsAppsRejectCorruptPlistBeforeRemoval(t *testing.T) {
	const appStart = `<plist><dict><key>com.demo.app</key><dict><key>ApplicationType</key><string>User</string><key>Ignored</key>`
	const appEnd = `</dict></dict></plist>`
	for _, tc := range []struct {
		name, source, diagnostic string
	}{
		{"truncated XML header", `<plist`, "EOF"},
		{"unexpected root", `<inventory><dict/></inventory>`, "invalid plist root"},
		{"missing root value", `<plist>`, "EOF"},
		{"missing root closing tag", `<plist><dict/>`, "EOF"},
		{"multiple root values", `<plist><dict/><dict/></plist>`, "invalid plist root contents"},
		{"corrupt trailing XML", `<plist><dict/></plist><`, "EOF"},
		{"namespaced value", `<plist><dict xmlns="urn:unexpected"/></plist>`, "invalid or excessively nested plist value"},
		{"dictionary missing key", appStart + `<dict><string>not a key</string></dict>` + appEnd, "invalid plist dictionary key"},
		{"nested dictionary key", appStart + `<dict><key><string>bad</string></key><string>value</string></dict>` + appEnd, "invalid nested plist scalar contents"},
		{"dictionary missing value", appStart + `<dict><key>unfinished</key>`, "EOF"},
		{"key used as dictionary value", appStart + `<dict><key>field</key><key>not a value</key></dict>` + appEnd, "invalid plist dictionary value"},
		{"truncated ignored array", appStart + `<array>`, "EOF"},
		{"unsupported ignored array element", appStart + `<array><set/></array>` + appEnd, "unsupported plist element"},
		{"key used as array value", appStart + `<array><key>not a value</key></array>` + appEnd, "invalid plist array value"},
		{"excessively nested ignored metadata", appStart + strings.Repeat(`<array>`, 130) + `<string>value</string>` + strings.Repeat(`</array>`, 130) + appEnd, "invalid or excessively nested plist value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, fixture := appsFixtureEnv(t)
			fixture.IOS = []byte(tc.source)
			appsSaveFixture(t, fixture)
			d := Device{Kind: "ios", NativeID: "EXACT-UDID"}
			apps, err := listApps(d, nil)
			if err == nil || !strings.Contains(err.Error(), tc.diagnostic) || apps != nil {
				t.Fatalf("corrupt inventory returned apps %#v, error %v; want %s", apps, err, tc.diagnostic)
			}
			if err := uninstallApp(d, "com.demo.app", nil); err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatalf("corrupt inventory authorized removal: %v", err)
			}
			for _, command := range appsCommands(t) {
				if len(command) > 2 && command[2] == "uninstall" {
					t.Fatalf("removal used partially parsed metadata: %q", command)
				}
			}
		})
	}
}

func TestInputFormatsAppsRejectInvalidDeviceInputs(t *testing.T) {
	backendTestEnv(t)
	for _, tc := range []struct {
		name, diagnostic string
		device           Device
	}{
		{name: "unknown kind", device: Device{Kind: "watchos"}, diagnostic: "unknown device kind"},
		{name: "unobserved Android port", device: Device{Kind: "android", NativeID: "Pixel"}, diagnostic: "observed Android emulator port"},
		{name: "out of range Android port", device: Device{Kind: "android", NativeID: "Pixel", Port: 65536}, diagnostic: "observed Android emulator port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			apps, err := listApps(tc.device, nil)
			if err == nil || !strings.Contains(err.Error(), tc.diagnostic) || apps != nil {
				t.Fatalf("invalid device returned apps %#v, error %v; want %s", apps, err, tc.diagnostic)
			}
			if err := uninstallApp(tc.device, "com.demo.app", nil); err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatalf("invalid device authorized removal: %v", err)
			}
		})
	}
}

func TestInputFormatsAppsFailClosedWhenSDKChanges(t *testing.T) {
	t.Run("iOS listing command fails", func(t *testing.T) {
		root, _ := appsFixtureEnv(t)
		backendTestTool(t, filepath.Join(root, "bin", "xcrun"), "echo 'simctl unavailable after SDK update' >&2; exit 1")
		d := Device{Kind: "ios", NativeID: "EXACT-UDID"}
		apps, err := listApps(d, nil)
		if err == nil || !strings.Contains(err.Error(), "simctl unavailable after SDK update") || apps != nil {
			t.Fatalf("SDK failure returned apps %#v, error %v", apps, err)
		}
		if err := uninstallApp(d, "com.demo.app", nil); err == nil || !strings.Contains(err.Error(), "simctl unavailable after SDK update") {
			t.Fatalf("SDK failure authorized removal: %v", err)
		}
	})
	t.Run("Android SDK no longer installed", func(t *testing.T) {
		backendTestEnv(t)
		apps, err := listApps(Device{Kind: "android", NativeID: "Pixel", Port: 5566}, nil)
		if !errors.Is(err, errSDKUnavailable) || apps != nil {
			t.Fatalf("missing SDK returned apps %#v, error %v", apps, err)
		}
	})
	t.Run("Android transport lost during identity verification", func(t *testing.T) {
		_, fixture := appsFixtureEnv(t)
		fixture.Transports = []string{"emulator-5566 device transport_id:78\n", "emulator-5566 offline transport_id:78\n"}
		appsSaveFixture(t, fixture)
		apps, err := listApps(Device{Kind: "android", NativeID: "Pixel", Port: 5566}, nil)
		if err == nil || !strings.Contains(err.Error(), "cannot identify a unique online adb transport") || apps != nil {
			t.Fatalf("lost transport returned apps %#v, error %v", apps, err)
		}
		for _, command := range appsCommands(t) {
			if len(command) > 1 && command[1] == "-t" {
				t.Fatalf("queried packages on a disconnected transport: %q", command)
			}
		}
	})
	t.Run("Android uninstall returns no acknowledgement", func(t *testing.T) {
		_, fixture := appsFixtureEnv(t)
		fixture.Uninstall = " \n\t"
		appsSaveFixture(t, fixture)
		if err := uninstallApp(Device{Kind: "android", NativeID: "Pixel", Port: 5566}, "com.demo.app", nil); err == nil || !strings.Contains(err.Error(), "Android uninstall failed: empty response") {
			t.Fatalf("unacknowledged removal reported success: %v", err)
		}
	})
}

func TestInputFormatsAppsRejectUnreadableFixtureState(t *testing.T) {
	for _, state := range []string{"missing inventory", "invalid inventory JSON", "unreadable removal history"} {
		t.Run(state, func(t *testing.T) {
			root := backendTestEnv(t)
			path := filepath.Join(root, "apps.json")
			t.Setenv("DEVLEASE_FAKE_FILE", path)
			if state != "missing inventory" {
				source := `{"apps":{"PHONE":[{"id":"com.demo.app","type":"user"}]}}`
				if state == "invalid inventory JSON" {
					source = `{"apps":`
				}
				if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if state == "unreadable removal history" {
				if err := os.Mkdir(backendFakeLogPath(path), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			d := Device{Kind: "ios", NativeID: "PHONE"}
			apps, err := listApps(d, nil)
			if err == nil || apps != nil {
				t.Fatalf("unavailable fixture returned apps %#v, error %v", apps, err)
			}
			if err := uninstallApp(d, "com.demo.app", nil); err == nil {
				t.Fatal("unavailable fixture authorized removal")
			}
		})
	}
}
