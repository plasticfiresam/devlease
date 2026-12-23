package guard

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func BenchmarkHookOrdinaryCommands(b *testing.B) {
	for _, command := range []string{
		"git status --short",
		"pwd && git diff --stat",
		"cat 'file with spaces' | wc -l",
	} {
		b.Run(command, func(b *testing.B) {
			input := `{"tool_name":"Bash","tool_input":{"command":` + jsonString(command) + `}}`
			reader := strings.NewReader(input)
			check := func(string, bool) ([]Device, error) {
				b.Fatal("ordinary command reached the registry/process boundary")
				return nil, nil
			}
			b.ReportAllocs()
			b.SetBytes(int64(len(input)))
			b.ResetTimer()
			for range b.N {
				reader.Reset(input)
				if code := Run("pretool", reader, io.Discard, check); code != 0 {
					b.Fatalf("ordinary command exited %d", code)
				}
			}
		})
	}
}

func poolDecision(command string, devices []Device) (int, string) {
	var stderr bytes.Buffer
	input := `{"tool_name":"Bash","tool_input":{"command":` + jsonString(command) + `}}`
	check := func(string, bool) ([]Device, error) {
		return devices, nil
	}
	code := Run("pretool", strings.NewReader(input), &stderr, check)
	return code, stderr.String()
}

func TestHookWrappedSDKCommandsCheckOwnership(t *testing.T) {
	for _, command := range []string{
		"flutter run -d UDID-PAD",
		"timeout 60 /opt/bin/flutter run -d UDID-PAD",
		"if true; then flutter run -d UDID-PAD; fi",
		"if flutter run -d UDID-PAD; then echo done; fi",
		"while true; do timeout 10 /opt/bin/flutter run -d UDID-PAD; done",
		"command -p adb -s UDID-PAD shell ls",
		"/usr/bin/timeout --signal TERM --kill-after=5s 60 /opt/bin/flutter run -d UDID-PAD",
		"gtimeout -s TERM -k 5s 60 /opt/bin/flutter run -d UDID-PAD",
		"sudo -u nobody /opt/bin/flutter run -d UDID-PAD",
		"env -u UNUSED X=1 /opt/bin/flutter run -d UDID-PAD",
		"nice -n 5 nohup /opt/bin/flutter run -d UDID-PAD",
		"/usr/bin/time -p /opt/bin/flutter run -d UDID-PAD",
		"stdbuf -oL setsid /opt/bin/flutter run -d UDID-PAD",
		"command -- /opt/bin/flutter run -d UDID-PAD",
		"exec -a app /opt/bin/flutter run -d UDID-PAD",
		`sh -c 'timeout 60 /opt/bin/flutter run -d UDID-PAD'`,
		`sh -ec 'timeout 60 /opt/bin/flutter run -d UDID-PAD'`,
		`bash -lc 'true; sh -c "timeout 60 /opt/bin/flutter run -d UDID-PAD"'`,
		`bash -c "sh -c \"timeout 60 /opt/bin/flutter run -d UDID-PAD\""`,
		`echo "$(timeout 60 /opt/bin/flutter run -d UDID-PAD)"`,
		"echo `timeout 60 /opt/bin/flutter run -d UDID-PAD`",
		`D=UDID-PAD; (true); timeout 60 /opt/bin/flutter run -d "$D"`,
		`D=UDID-PAD; sh -c 'timeout 60 /opt/bin/flutter run -d "$D"'`,
		`D=UDID-PAD sh -c 'flutter run -d "$D"'`,
		`env D=UDID-PAD timeout 10 bash -ec 'flutter run -d "$D"'`,
		`sh -c "echo '$(flutter run -d UDID-PAD)'"`,
		`D=UDID-PAD; D=UDID-PHONE sh -c "echo '$(flutter run -d "$D")'"`,
		`D=UDID-PAD; D=UDID-PHONE sh -c "flutter run -d $D"`,
		`D=UDID-PAD; D=UDID-PHONE sh -c "flutter run -d ${D}"`,
		`D=UDID-PHONE; D=UDID-PAD sh -c "flutter run -d \$D"`,
		`D=UDID-PAD; out="$(timeout 60 /opt/bin/flutter run -d "$D")"`,
		"go test -tags flutter ./... && timeout 60 /opt/bin/flutter run -d UDID-PAD",
		"timeout 60 devlease status | timeout 60 /opt/bin/flutter run -d UDID-PAD",
		"xcrun --sdk iphonesimulator simctl boot UDID-PAD",
		"timeout 60 adb -s UDID-PAD shell echo --help",
		"run-ios UDID-PAD",
	} {
		for _, state := range []struct {
			name   string
			device Device
			reason string
		}{
			{"idle", Device{NativeID: "UDID-PAD", Kind: "ios"}, "DEVICE_NOT_LEASED"},
			{"foreign", Device{NativeID: "UDID-PAD", Kind: "ios", Leased: true}, "LEASE_NOT_OWNED"},
			{"owned", Device{NativeID: "UDID-PAD", Kind: "ios", Leased: true, Owned: true}, ""},
		} {
			t.Run(state.name+"/"+command, func(t *testing.T) {
				code, stderr := poolDecision(command, []Device{state.device})
				if state.reason == "" {
					if code != 0 || stderr != "" {
						t.Fatalf("owned device: exit %d, stderr %q", code, stderr)
					}
				} else if code != 2 || !strings.Contains(stderr, state.reason) {
					t.Fatalf("exit %d, stderr %q; want %s", code, stderr, state.reason)
				}
			})
		}
	}
}

func TestHookParentExpansionPreservesDeviceDisplayNames(t *testing.T) {
	pool := testPool()
	pool[0].Name = "iPad Pro 11-inch (M5)"
	for _, tc := range []struct {
		command string
		want    int
	}{
		{`D='iPad Pro 11-inch (M5)'; D=UDID-PHONE sh -c "xcrun simctl boot '$D'"`, 2},
		{`D='iPad Pro 11-inch (M5)'; D=UDID-PHONE sh -c "xcrun simctl boot \"${D}\""`, 2},
		{`D=UDID-PHONE; D='iPad Pro 11-inch (M5)' sh -c "xcrun simctl boot '$D'"`, 0},
	} {
		if code, reason := poolDecision(tc.command, pool); code != tc.want || code == 2 && !strings.Contains(reason, "DEVICE_NOT_LEASED") {
			t.Errorf("%s: got %d %q, want %d", tc.command, code, reason, tc.want)
		}
	}
}

func TestHookNestedCommandsCheckOnlyTheirOwnTargets(t *testing.T) {
	for _, command := range []string{
		`sh -c 'git grep UDID-PAD; timeout 60 /opt/bin/flutter run -d UDID-PHONE'`,
		`echo UDID-PAD "$(flutter run -d UDID-PHONE)"`,
		`sh -c 'D=UDID-PAD; D=UDID-PHONE; flutter run -d "$D"'`,
		`D=UDID-PHONE; sh -c 'D=UDID-PAD'; flutter run -d "$D"`,
		`D=UDID-PHONE; D=UDID-PAD sh -c 'true'; flutter run -d "$D"`,
		`D=UDID-PAD; D=UDID-PHONE sh -c 'flutter run -d "$D"'`,
		`D=UDID-PHONE; D=UDID-PAD sh -c "flutter run -d $D"`,
		`D=UDID-PAD; D=UDID-PHONE sh -c "flutter run -d \${D}"`,
		`sh -c 'echo "no device"'; git grep '$(flutter run -d UDID-PAD)'`,
	} {
		if reason := checkPlan(parseCommand(command), testPool()); reason != "" {
			t.Errorf("%s: unexpected refusal %s", command, reason)
		}
	}
}

func TestHookCommandClassificationPreservesSDKOperations(t *testing.T) {
	for _, command := range []string{
		`scrcpy -s emulator-5554`,
		`"$ADB" -s emulator-5554 shell ls`,
		`S=emulator-5554; "$ADB" -s "$S" shell ls`,
		`S=emulator-5554; out="$($ADB -s $S shell wm size)"`,
		`bash -c '/opt/sdk/flutter run -d UDID-PAD'`,
		`out="$(/opt/sdk/simctl boot UDID-PAD)"`,
		`out="$(xcrun simctl boot UDID-PAD)" devlease status`,
		`echo "$(/opt/platform-tools/adb -s emulator-5554 shell ls)"`,
		`env X=1 /opt/bin/adb -s emulator-5554 shell ls`,
		`DEVLEASE_HOLDER=a devlease status && scrcpy -s emulator-5554`,
		`emulator -avd Pixel_8_API_35`,
		`xcodebuild test -destination id=UDID-PAD`,
		`sh -c 'adb devices; timeout 60 /opt/bin/flutter run -d UDID-PAD'`,
	} {
		t.Run(command, func(t *testing.T) {
			code, stderr := poolDecision(command, testPool())
			if code != 2 || !strings.Contains(stderr, "DEVICE_NOT_LEASED") {
				t.Fatalf("exit %d, stderr %q; want DEVICE_NOT_LEASED", code, stderr)
			}
		})
	}
}

func TestHookProbeCommandRecognition(t *testing.T) {
	for _, command := range []string{"devlease hook probe", " /path/devlease\thook\nprobe ", "devlease\u2003hook\u2003probe"} {
		if !probeCommand(command) {
			t.Errorf("missed probe %q", command)
		}
	}
	for _, command := range []string{
		"devlease/ hook probe", "devlease hook probe; ls", "echo devlease hook probe",
		"devlease hook probe && true", "DEVLEASE_BIN=/opt/bin/devlease hook probe",
	} {
		if probeCommand(command) {
			t.Errorf("false probe %q", command)
		}
	}
}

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
			code := Run("pretool", bytes.NewReader(input), &stderr, func(string, bool) ([]Device, error) {
				return testPool(), nil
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
	device := Device{
		NativeID: "id\"\\\b\f\r\n\t\x01é\U00010437",
		Name:     "name\"\\\b\f\r\n\t",
		Kind:     "android",
		Port:     5554,
	}
	var stderr bytes.Buffer
	code := Run("pretool", strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"adb -s emulator-5554 shell ls"}}`), &stderr, func(string, bool) ([]Device, error) {
		return []Device{device}, nil
	})
	wantMetadata := `device "name\"\\\b\f\r\n\t" (id "id\"\\\b\f\r\n\t\u0001\u00e9\ud801\udc37")`
	if code != 2 || !strings.Contains(stderr.String(), wantMetadata) {
		t.Fatalf("exit %d, diagnostic %q; want JSON-escaped metadata %s", code, stderr.String(), wantMetadata)
	}
	if strings.Contains(stderr.String(), "Next: devlease acquire ") || !strings.Contains(stderr.String(), "Next: devlease status --json") {
		t.Fatalf("control characters produced an executable acquire hint: %q", stderr.String())
	}
}
