package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInputFormatsHookMultilineReviewArguments(t *testing.T) {
	for _, tc := range []struct {
		name, command, reason string
	}{
		{
			name:    "escaped quotes in multiline review",
			command: "gh pr create --body \"Release \\\"example\\\"\nDo not run xcrun simctl create X Y Z\"",
		},
		{
			name:    "continued command with literal heredoc",
			command: "glab mr create \\\n --description \"$(cat <<\"BODY\"\nExample: xcrun simctl clone X Y\nBODY\n)\"",
		},
		{
			name:    "heredoc does not consume following command",
			command: "gh pr create --body \"$(cat <<'BODY'\nxcrun simctl clone X Y\nBODY\n)\" && adb -s emulator-5554 shell ls",
			reason:  "DEVICE_NOT_LEASED",
		},
		{
			name:    "executable substitution in multiline review",
			command: "gh pr create --body \"Release \\\"example\\\"\n$(xcrun simctl clone X Y)\"",
			reason:  "DIRECT_CREATION_FORBIDDEN",
		},
		{
			name:    "unterminated multiline review remains inspected",
			command: "gh pr create --body \"Release notes\nxcrun simctl clone X Y",
			reason:  "DIRECT_CREATION_FORBIDDEN",
		},
		{
			name:    "unterminated heredoc remains inspected",
			command: "gh pr create --body \"$(cat <<'BODY'\nxcrun simctl clone X Y",
			reason:  "DIRECT_CREATION_FORBIDDEN",
		},
		{
			name:    "unquoted heredoc substitution remains inspected",
			command: "gh pr create --body \"$(cat <<BODY\n$(xcrun simctl clone X Y)\nBODY\n)\"",
			reason:  "DIRECT_CREATION_FORBIDDEN",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, err := json.Marshal(map[string]any{"tool_name": "Bash", "tool_input": map[string]string{"command": tc.command}})
			if err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			code := hookRun("pretool", bytes.NewReader(input), &stderr, func(plan hookPlan) (string, error) {
				return hookCheck(plan, hookTestPool()), nil
			})
			if tc.reason == "" {
				if code != 0 || stderr.Len() != 0 {
					t.Fatalf("literal review was refused: exit %d, diagnostic %q", code, stderr.String())
				}
			} else if code != 2 || !strings.Contains(stderr.String(), tc.reason) {
				t.Fatalf("exit %d, diagnostic %q; want refusal %s", code, stderr.String(), tc.reason)
			}
		})
	}
}

func TestInputFormatsHookDiagnosticsEscapeDeviceMetadata(t *testing.T) {
	device := hookDevice{
		nativeID: "id\"\\\b\f\r\n\t\x01é\U00010437",
		name:     "name\"\\\b\f\r\n\t",
		kind:     "android",
		port:     5554,
	}
	var stderr bytes.Buffer
	code := hookRun("pretool", strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"adb -s emulator-5554 shell ls"}}`), &stderr, func(plan hookPlan) (string, error) {
		return hookCheck(plan, []hookDevice{device}), nil
	})
	wantMetadata := `device "name\"\\\b\f\r\n\t" (id "id\"\\\b\f\r\n\t\u0001\u00e9\ud801\udc37")`
	if code != 2 || !strings.Contains(stderr.String(), wantMetadata) {
		t.Fatalf("exit %d, diagnostic %q; want JSON-escaped metadata %s", code, stderr.String(), wantMetadata)
	}
	if strings.Contains(stderr.String(), "Next: devlease acquire ") || !strings.Contains(stderr.String(), "Next: devlease status --json") {
		t.Fatalf("control characters produced an executable acquire hint: %q", stderr.String())
	}
}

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
