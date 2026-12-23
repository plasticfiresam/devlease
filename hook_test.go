package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func hookTestEvent(t *testing.T, event, input string) (int, string) {
	t.Helper()
	directory := t.TempDir()
	in, err := os.Create(filepath.Join(directory, "input"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := in.Close(); err != nil {
			t.Error(err)
		}
	}()
	if _, err := in.WriteString(input); err != nil {
		t.Fatal(err)
	}
	if _, err := in.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	out, err := os.Create(filepath.Join(directory, "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := out.Close(); err != nil {
			t.Error(err)
		}
	}()
	stdin, stderr := os.Stdin, os.Stderr
	os.Stdin, os.Stderr = in, out
	defer func() { os.Stdin, os.Stderr = stdin, stderr }()
	code := hook(event)
	data, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	return code, string(data)
}

func TestHookIrrelevantCommandsDoNotAccessRegistry(t *testing.T) {
	// A regular file cannot hold a registry. The fast path must not try to open it.
	blockedDirectory := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blockedDirectory, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVLEASE_DIR", blockedDirectory)
	for _, command := range []string{
		"git status", "git status --short", "ls", "go build ./...",
		"pwd && git diff --stat", "cat 'file with spaces' | wc -l",
		"go test -tags flutter ./...", "git grep 'flutter run'",
		"command -v adb", "command -V adb", "command -pv /opt/bin/adb",
		"git grep 'flutter run --device-id UDID-PAD'", "git grep 'adb -s emulator-5554 shell'",
		`echo 'xcodebuild test -destination id=UDID-PAD'`,
		"git grep 'adb shell'", "echo /opt/bin/flutter run -d UDID-PAD",
		"go test ./internal/adb", "npm run test -- ./flutter",
		`bash -c 'go test -tags flutter ./...; git grep "flutter run"'`,
		`go test ./internal/adb -ldflags "-X main.version=$(git describe --tags)"`,
		"adb version", "adb devices", "adb devices -l", "adb --help",
		"/opt/platform-tools/adb -s emulator-5554 version",
		"timeout 60 /opt/bin/adb devices -l",
		"env X=flutter nice -n 5 /opt/bin/adb --help",
		`sh -c 'adb version; adb devices; adb --help'`,
	} {
		input := `{"tool_name":"Bash","tool_input":{"command":` + hookJSON(command) + `}}`
		if code, stderr := hookTestEvent(t, "pretool", input); code != 0 || stderr != "" {
			t.Errorf("%q: exit %d, stderr %q", command, code, stderr)
		}
	}
	for _, input := range []string{
		`{"tool_name":"Read","tool_input":"not shell arguments"}`,
		`{"tool_name":"Bash","tool_input":null}`,
		`{"tool_name":"Bash","tool_input":{"command":""}}`,
	} {
		if code, stderr := hookTestEvent(t, "pretool", input); code != 0 || stderr != "" {
			t.Errorf("irrelevant event %s: exit %d, stderr %q", input, code, stderr)
		}
	}
}

func TestHookFastPathSkipsOSChecksWithExistingRegistry(t *testing.T) {
	t.Setenv("DEVLEASE_DIR", t.TempDir())
	db, err := openDB(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := db.Tx(func() error {
		if _, err := db.Exec("INSERT INTO devices(id,kind,native_id,name,profile) VALUES(1,'ios','UDID-PAD','iPad','tablet'),(2,'ios','UDID-PID','PID device','phone')"); err != nil {
			return err
		}
		if _, err := db.Exec("INSERT INTO leases(id,device_id,holder,pid,acquired_at,expires_at) VALUES(1,1,'test',?,1,2)", os.Getpid()); err != nil {
			return err
		}
		// Above both platforms' PID limits: a kernel existence query reports
		// ESRCH without relying on process reuse or clock-dependent birth dates.
		_, err := db.Exec("INSERT INTO leases(id,device_id,holder,pid,acquired_at,expires_at) VALUES(2,2,'test',?,?,?)", 1<<30, now(), now()+3600)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Inject the entire expensive boundary, not a ps replacement: a control
	// command must reach the real kernel process query and the real registry
	// reaper. Ordinary commands must reach neither, even with an existing DB.
	osChecks := 0
	check := func(plan hookPlan) (string, error) {
		osChecks++
		return hookRegistryCheck(plan)
	}
	assertLease := func(id int, reason string) {
		t.Helper()
		row, err := db.One("SELECT released_at,end_reason FROM leases WHERE id=?", id)
		if err != nil {
			t.Fatal(err)
		}
		if row == nil || (row["released_at"] != nil) != (reason != "") || row.S("end_reason") != reason {
			t.Fatalf("lease %d after hook: %#v; want end reason %q", id, row, reason)
		}
	}
	for _, command := range []string{
		"git status", "git status --short", "ls", "go build ./...",
		"go test ./...", "npm run build", "git push", "npm install",
		"pwd && git diff --stat", "cat 'file with spaces' | wc -l",
		"glab mr create --description 'Example: xcrun simctl create X Y Z'",
	} {
		var stderr bytes.Buffer
		input := `{"tool_name":"Bash","tool_input":{"command":` + hookJSON(command) + `}}`
		if code := hookRun("pretool", strings.NewReader(input), &stderr, check); code != 0 || stderr.Len() != 0 {
			t.Fatalf("%q: exit %d, stderr %q", command, code, stderr.String())
		}
		if osChecks != 0 {
			t.Fatalf("%q reached the registry/process boundary %d times", command, osChecks)
		}
		assertLease(1, "")
		assertLease(2, "")
	}

	var stderr bytes.Buffer
	input := `{"tool_name":"Bash","tool_input":{"command":"xcrun simctl boot UDID-PAD"}}`
	if code := hookRun("pretool", strings.NewReader(input), &stderr, check); code != 2 || !strings.Contains(stderr.String(), "DEVICE_NOT_LEASED") {
		t.Fatalf("device control: exit %d, stderr %q", code, stderr.String())
	}
	if osChecks != 1 {
		t.Fatalf("device control reached the real OS boundary %d times; want 1", osChecks)
	}
	assertLease(1, "expired")
	assertLease(2, "holder-dead")
}

func BenchmarkHookOrdinaryCommands(b *testing.B) {
	for _, command := range []string{
		"git status --short",
		"pwd && git diff --stat",
		"cat 'file with spaces' | wc -l",
	} {
		b.Run(command, func(b *testing.B) {
			input := `{"tool_name":"Bash","tool_input":{"command":` + hookJSON(command) + `}}`
			reader := strings.NewReader(input)
			check := func(hookPlan) (string, error) {
				b.Fatal("ordinary command reached the registry/process boundary")
				return "", nil
			}
			b.ReportAllocs()
			b.SetBytes(int64(len(input)))
			b.ResetTimer()
			for range b.N {
				reader.Reset(input)
				if code := hookRun("pretool", reader, io.Discard, check); code != 0 {
					b.Fatalf("ordinary command exited %d", code)
				}
			}
		})
	}
}

func TestHookBrokenRegistryIsDiagnosticForDeviceCommandsAndProbe(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("DEVLEASE_DIR", directory)
	if err := os.WriteFile(filepath.Join(directory, "devlease.db"), []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{
		"xcrun simctl create X Y Z", "adb -s emulator-5554 shell ls", "devlease hook probe",
		"timeout 60 /opt/bin/flutter run -d UDID-PAD",
		"sudo -u nobody timeout --signal TERM 60 /opt/bin/flutter run -d UDID-PAD",
		"go test -tags flutter ./... && timeout 60 /opt/bin/flutter run -d UDID-PAD",
		`sh -c 'timeout 60 /opt/bin/flutter run -d UDID-PAD'`,
		"adb -s emulator-5554 shell echo --help",
	} {
		input := `{"tool_name":"Bash","tool_input":{"command":` + hookJSON(command) + `}}`
		code, stderr := hookTestEvent(t, "pretool", input)
		if code != 2 || !strings.Contains(stderr, "REGISTRY_UNAVAILABLE") {
			t.Errorf("%q: exit %d, stderr %q", command, code, stderr)
		}
		if strings.Contains(stderr, "GUARD_VERIFIED") {
			t.Errorf("broken registry incorrectly verified guard: %s", stderr)
		}
	}
	if code, stderr := hookTestEvent(t, "probe", ""); code != 1 || !strings.Contains(stderr, "GUARD_NOT_VERIFIED") {
		t.Errorf("direct probe: exit %d, stderr %q", code, stderr)
	}
}

func hookPoolDecision(command string, devices []hookDevice) (int, string) {
	var stderr bytes.Buffer
	input := `{"tool_name":"Bash","tool_input":{"command":` + hookJSON(command) + `}}`
	check := func(plan hookPlan) (string, error) {
		return hookCheck(plan, devices), nil
	}
	code := hookRun("pretool", strings.NewReader(input), &stderr, check)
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
			device hookDevice
			reason string
		}{
			{"idle", hookDevice{nativeID: "UDID-PAD", kind: "ios"}, "DEVICE_NOT_LEASED"},
			{"foreign", hookDevice{nativeID: "UDID-PAD", kind: "ios", leased: true}, "LEASE_NOT_OWNED"},
			{"owned", hookDevice{nativeID: "UDID-PAD", kind: "ios", leased: true, owned: true}, ""},
		} {
			t.Run(state.name+"/"+command, func(t *testing.T) {
				code, stderr := hookPoolDecision(command, []hookDevice{state.device})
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
	pool := hookTestPool()
	pool[0].name = "iPad Pro 11-inch (M5)"
	for _, tc := range []struct {
		command string
		want    int
	}{
		{`D='iPad Pro 11-inch (M5)'; D=UDID-PHONE sh -c "xcrun simctl boot '$D'"`, 2},
		{`D='iPad Pro 11-inch (M5)'; D=UDID-PHONE sh -c "xcrun simctl boot \"${D}\""`, 2},
		{`D=UDID-PHONE; D='iPad Pro 11-inch (M5)' sh -c "xcrun simctl boot '$D'"`, 0},
	} {
		if code, reason := hookPoolDecision(tc.command, pool); code != tc.want || code == 2 && !strings.Contains(reason, "DEVICE_NOT_LEASED") {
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
		if reason := hookCheck(hookParse(command), hookTestPool()); reason != "" {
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
			code, stderr := hookPoolDecision(command, hookTestPool())
			if code != 2 || !strings.Contains(stderr, "DEVICE_NOT_LEASED") {
				t.Fatalf("exit %d, stderr %q; want DEVICE_NOT_LEASED", code, stderr)
			}
		})
	}
}

func TestHookMalformedInputCannotAuthorizeWork(t *testing.T) {
	if code, stderr := hookTestEvent(t, "pretool", "{broken"); code != 2 || !strings.Contains(stderr, "INVALID_HOOK_INPUT") {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
}

func TestHookProbeCommandRecognition(t *testing.T) {
	for _, command := range []string{"devlease hook probe", " /path/devlease\thook\nprobe ", "devlease\u2003hook\u2003probe"} {
		if !hookProbeCommand(command) {
			t.Errorf("missed probe %q", command)
		}
	}
	for _, command := range []string{
		"devlease/ hook probe", "devlease hook probe; ls", "echo devlease hook probe",
		"devlease hook probe && true", "DEVLEASE_BIN=/opt/bin/devlease hook probe",
	} {
		if hookProbeCommand(command) {
			t.Errorf("false probe %q", command)
		}
	}
}
