package devlease

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type appsToolFixture struct {
	IOS         []byte   `json:"ios"`
	Converted   []byte   `json:"converted"`
	All         string   `json:"all"`
	System      string   `json:"system"`
	User        string   `json:"user"`
	Identity    string   `json:"identity"`
	Transports  []string `json:"transports"`
	Uninstall   string   `json:"uninstall"`
	Locks       []string `json:"locks"`
	DelayMillis int      `json:"delay_millis"`
}

// TestAppsToolProcess is re-entered only by the SDK subprocess fixtures.
func TestAppsToolProcess(t *testing.T) {
	if os.Getenv("APPS_TOOL_PROCESS") != "1" {
		return
	}
	if err := appsToolProcess(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func appsToolProcess() error {
	var fixture appsToolFixture
	raw, err := os.ReadFile(os.Getenv("APPS_FIXTURE"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		return err
	}
	for i, path := range fixture.Locks {
		file := os.NewFile(uintptr(3+i), path)
		actual, statErr := file.Stat()
		expected, pathErr := os.Stat(path)
		if statErr != nil || pathErr != nil || !os.SameFile(actual, expected) {
			return fmt.Errorf("missing inherited lock %d", i)
		}
	}
	var args []string
	for i, arg := range os.Args {
		if arg == "--" {
			args = append([]string{filepath.Base(os.Args[i+1])}, os.Args[i+2:]...)
			break
		}
	}
	logPath := os.Getenv("APPS_COMMANDS")
	previous, err := os.ReadFile(logPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		return err
	}
	log, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if _, err := log.Write(append(encoded, '\n')); err != nil {
		log.Close()
		return err
	}
	if err := log.Close(); err != nil {
		return err
	}
	if fixture.DelayMillis > 0 {
		time.Sleep(time.Duration(fixture.DelayMillis) * time.Millisecond)
	}
	var output []byte
	switch {
	case reflect.DeepEqual(args, []string{"xcrun", "simctl", "listapps", "EXACT-UDID"}):
		output = fixture.IOS
	case reflect.DeepEqual(args, []string{"plutil", "-convert", "xml1", "-o", "-", "--", "-"}):
		input, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		if !bytes.Equal(input, fixture.IOS) {
			return fmt.Errorf("plist bytes changed: %x", input)
		}
		output = fixture.Converted
	case reflect.DeepEqual(args, []string{"xcrun", "simctl", "uninstall", "EXACT-UDID", "com.demo.app"}):
	case reflect.DeepEqual(args, []string{"adb", "devices", "-l"}):
		index := bytes.Count(previous, []byte(`["adb","devices","-l"]`))
		transport := fixture.Transports[min(index, len(fixture.Transports)-1)]
		output = []byte("List of devices attached\n" + transport)
	case reflect.DeepEqual(args, []string{"adb", "-s", "emulator-5566", "emu", "avd", "name"}):
		output = []byte(fixture.Identity + "\nOK\n")
	case len(args) >= 4 && reflect.DeepEqual(args[:3], []string{"adb", "-t", "78"}):
		switch strings.Join(args[3:], " ") {
		case "shell pm list packages":
			output = []byte(fixture.All)
		case "shell pm list packages -s":
			output = []byte(fixture.System)
		case "shell pm list packages -3":
			output = []byte(fixture.User)
		case "uninstall com.demo.app":
			output = []byte(fixture.Uninstall)
		default:
			return fmt.Errorf("unexpected pinned command %q", args)
		}
	default:
		return fmt.Errorf("unexpected command %q", args)
	}
	_, err = os.Stdout.Write(output)
	return err
}

func appsFixtureEnv(t *testing.T) (string, *appsToolFixture) {
	t.Helper()
	root := backendTestEnv(t)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("APPS_TOOL_PROCESS", "1")
	// SDK fixtures re-enter the test binary; avoid the race runtime's default
	// one-second exit delay for every short-lived command.
	t.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	t.Setenv("APPS_FIXTURE", filepath.Join(root, "apps.json"))
	t.Setenv("APPS_COMMANDS", filepath.Join(root, "commands.jsonl"))
	for _, tool := range []string{"xcrun", "plutil", "adb"} {
		backendTestTool(t, filepath.Join(root, "bin", tool), "exec "+backendShellQuote(binary)+" -test.run=^TestAppsToolProcess$ -- \"$0\" \"$@\"")
	}
	fixture := &appsToolFixture{
		Identity: "Pixel", Transports: []string{"emulator-5566 device product:sdk transport_id:78\n"},
		Uninstall: "Success\n", All: "package:com.demo.app\npackage:com.android.settings\npackage:com.demo.unknown\npackage:com.updated.system\n",
		System: "package:com.android.settings\npackage:com.updated.system\n", User: "package:com.demo.app\npackage:com.updated.system\n",
	}
	appsSaveFixture(t, fixture)
	return root, fixture
}

func appsSaveFixture(t *testing.T, fixture *appsToolFixture) {
	t.Helper()
	raw, err := json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("APPS_FIXTURE"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func appsCommands(t *testing.T) [][]string {
	t.Helper()
	raw, err := os.ReadFile(os.Getenv("APPS_COMMANDS"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var result [][]string
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte{'\n'}) {
		var command []string
		if err := json.Unmarshal(line, &command); err != nil {
			t.Fatal(err)
		}
		result = append(result, command)
	}
	return result
}

func appsLockFixtures(t *testing.T, root string, fixture *appsToolFixture) []*os.File {
	t.Helper()
	var locks []*os.File
	for _, name := range []string{"avd.lock", "port.lock"} {
		path := filepath.Join(root, name)
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { file.Close() })
		locks = append(locks, file)
		fixture.Locks = append(fixture.Locks, path)
	}
	appsSaveFixture(t, fixture)
	return locks
}

const appsIOSInventory = `<?xml version="1.0"?><!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd"><plist version="1.0"><dict>
<key>com.demo.app</key><dict><key>ApplicationType</key><string>User</string><key>CFBundleDisplayName</key><string>Demo</string><key>Ignored</key><array><integer>1</integer><true/></array></dict>
<key>com.apple.settings</key><dict><key>ApplicationType</key><string>System</string></dict>
<key>com.demo.unknown</key><dict><key>CFBundleName</key><integer>42</integer></dict>
</dict></plist>`

func TestAppsIOSNamesTypesLocksAndFreshUninstall(t *testing.T) {
	root, fixture := appsFixtureEnv(t)
	fixture.IOS = []byte(appsIOSInventory)
	locks := appsLockFixtures(t, root, fixture)
	d := Device{Kind: "ios", NativeID: "EXACT-UDID"}
	apps, err := listApps(d, locks)
	if err != nil {
		t.Fatal(err)
	}
	name := "Demo"
	want := []installedApp{{ID: "com.apple.settings", Type: "system"}, {ID: "com.demo.app", Name: &name, Type: "user", Removable: true}, {ID: "com.demo.unknown", Type: "unknown"}}
	if !reflect.DeepEqual(apps, want) {
		t.Fatalf("apps = %#v, want %#v", apps, want)
	}
	for _, id := range []string{"com.apple.settings", "com.demo.unknown", "com.demo.missing", "com.demo.app;bad"} {
		if err := uninstallApp(d, id, locks); err == nil {
			t.Fatalf("uninstall accepted %q", id)
		}
	}
	if err := uninstallApp(d, "com.demo.app", locks); err != nil {
		t.Fatal(err)
	}
	fixture.IOS = []byte(`<plist><dict/></plist>`)
	appsSaveFixture(t, fixture)
	if err := uninstallApp(d, "com.demo.app", locks); err == nil {
		t.Fatal("uninstalled an app absent from the fresh inventory")
	}
	count := 0
	for _, command := range appsCommands(t) {
		if len(command) > 2 && command[2] == "uninstall" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("uninstall commands = %d", count)
	}
}

func TestAppsIOSConvertsNonXMLWithoutLosingBytes(t *testing.T) {
	// Generated by plistlib in binary format, including a non-string metadata
	// value, a nested array, and raw bytes that are not valid UTF-8.
	binary, err := base64.StdEncoding.DecodeString("YnBsaXN0MDDTAQIDBAcPXxASY29tLmFwcGxlLnNldHRpbmdzXGNvbS5kZW1vLmFwcF8QEGNvbS5kZW1vLnVua25vd27RBQZfEA9BcHBsaWNhdGlvblR5cGVWU3lzdGVt0wUICQoLDF8QE0NGQnVuZGxlRGlzcGxheU5hbWVXSWdub3JlZFRVc2VyVERlbW+iDQ4QAQnREBFcQ0ZCdW5kbGVOYW1lECoIDyQxREdZYGd9hYqPkpSVmKUAAAAAAAABAQAAAAAAAAASAAAAAAAAAAAAAAAAAAAApw==")
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range [][]byte{[]byte("{ OpenStep plist; }"), binary} {
		t.Run(fmt.Sprintf("%x", source[:4]), func(t *testing.T) {
			root, fixture := appsFixtureEnv(t)
			fixture.IOS, fixture.Converted = source, []byte(appsIOSInventory)
			locks := appsLockFixtures(t, root, fixture)
			apps, err := listApps(Device{Kind: "ios", NativeID: "EXACT-UDID"}, locks)
			if err != nil || len(apps) != 3 {
				t.Fatalf("apps = %#v, error = %v", apps, err)
			}
		})
	}
}

func TestAppsIOSConversionSharesDeadlineAndLocks(t *testing.T) {
	root, fixture := appsFixtureEnv(t)
	fixture.IOS, fixture.Converted = []byte("{ OpenStep plist; }"), []byte(appsIOSInventory)
	fixture.DelayMillis = 600
	locks := appsLockFixtures(t, root, fixture)
	_, err := appsListIOS(Device{Kind: "ios", NativeID: "EXACT-UDID"}, locks, time.Now().Add(time.Second))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("conversion deadline error = %v", err)
	}
	commands := appsCommands(t)
	if len(commands) != 2 || commands[1][0] != "plutil" {
		t.Fatalf("conversion did not receive remaining deadline: %q", commands)
	}
}

func TestAppsEmptySDKInventoriesEncodeAsArrays(t *testing.T) {
	for _, kind := range []string{"ios", "android"} {
		t.Run(kind, func(t *testing.T) {
			_, fixture := appsFixtureEnv(t)
			fixture.IOS = []byte(`<plist><dict/></plist>`)
			fixture.All, fixture.System, fixture.User = "", "", ""
			appsSaveFixture(t, fixture)
			d := Device{Kind: kind, NativeID: "EXACT-UDID"}
			if kind == "android" {
				d.NativeID, d.Port = "Pixel", 5566
			}
			apps, err := listApps(d, nil)
			encoded, encodeErr := json.Marshal(apps)
			if err != nil || encodeErr != nil || string(encoded) != "[]" {
				t.Fatalf("empty apps = %s, error = %v, encode = %v", encoded, err, encodeErr)
			}
		})
	}
}

func TestAppsIOSRejectsMalformedInventories(t *testing.T) {
	for _, source := range []string{
		`<plist><array/></plist>`, `<plist><dict><key>com.demo.app</key><string>bad</string></dict></plist>`,
		`<plist><dict><key>com.demo.app</key><dict/><key>com.demo.app</key><dict/></dict></plist>`,
		`<plist><dict><key>com.demo.app</key><dict><key>ApplicationType</key><string>User</string><key>ApplicationType</key><string>System</string></dict></dict></plist>`,
		`<!DOCTYPE plist [<!ENTITY x SYSTEM "file:///etc/passwd">]><plist><dict><key>com.demo.app</key><dict><key>CFBundleName</key><string>&x;</string></dict></dict></plist>`,
		`<plist><dict/></plist><plist><dict/></plist>`,
	} {
		t.Run(source, func(t *testing.T) {
			_, fixture := appsFixtureEnv(t)
			fixture.IOS, fixture.Converted = []byte(source), []byte(source)
			appsSaveFixture(t, fixture)
			if _, err := listApps(Device{Kind: "ios", NativeID: "EXACT-UDID"}, nil); err == nil {
				t.Fatal("accepted malformed inventory")
			}
		})
	}
}

func TestAppsAndroidPinnedTypesLocksAndUninstallFailure(t *testing.T) {
	root, fixture := appsFixtureEnv(t)
	locks := appsLockFixtures(t, root, fixture)
	d := Device{Kind: "android", NativeID: "Pixel", Port: 5566}
	apps, err := listApps(d, locks)
	if err != nil {
		t.Fatal(err)
	}
	want := []installedApp{{ID: "com.android.settings", Type: "system"}, {ID: "com.demo.app", Type: "user", Removable: true}, {ID: "com.demo.unknown", Type: "unknown"}, {ID: "com.updated.system", Type: "system"}}
	if !reflect.DeepEqual(apps, want) {
		t.Fatalf("apps = %#v, want %#v", apps, want)
	}
	for _, id := range []string{"com.android.settings", "com.updated.system", "com.demo.unknown", "com.demo.absent", "com.demo.app;bad"} {
		if err := uninstallApp(d, id, locks); err == nil {
			t.Fatalf("uninstall accepted %q", id)
		}
	}
	if err := uninstallApp(d, "com.demo.app", locks); err != nil {
		t.Fatal(err)
	}
	fixture.Uninstall = "Failure [DELETE_FAILED_INTERNAL_ERROR]"
	appsSaveFixture(t, fixture)
	if err := uninstallApp(d, "com.demo.app", locks); err == nil || !strings.Contains(err.Error(), "DELETE_FAILED") {
		t.Fatalf("uninstall error = %v", err)
	}
	fixture.All = "package:com.android.settings\n"
	appsSaveFixture(t, fixture)
	beforeMissing := len(appsCommands(t))
	if err := uninstallApp(d, "com.demo.app", locks); err == nil {
		t.Fatal("uninstalled an app absent from the fresh Android inventory")
	}
	for _, command := range appsCommands(t)[beforeMissing:] {
		if len(command) > 3 && command[3] == "uninstall" {
			t.Fatalf("removed an absent app: %q", command)
		}
	}
	fixture.Identity = "Recycled_AVD"
	appsSaveFixture(t, fixture)
	before := len(appsCommands(t))
	if err := uninstallApp(d, "com.demo.app", locks); err == nil || !strings.Contains(err.Error(), "expected AVD") {
		t.Fatalf("identity error = %v", err)
	}
	for _, command := range appsCommands(t)[before:] {
		if len(command) > 3 && (command[3] == "shell" || command[3] == "uninstall") {
			t.Fatalf("accessed recycled AVD: %q", command)
		}
	}
}

func TestAppsAndroidRejectsChangedMissingOrAmbiguousTransport(t *testing.T) {
	for name, transports := range map[string][]string{
		"changed":      {"emulator-5566 device transport_id:78\n", "emulator-5566 device transport_id:79\n"},
		"missing":      {"emulator-5566 offline transport_id:78\n"},
		"ambiguous":    {"emulator-5566 device transport_id:78\nemulator-5566 device transport_id:79\n"},
		"no transport": {"emulator-5566 device product:sdk\n"},
	} {
		t.Run(name, func(t *testing.T) {
			_, fixture := appsFixtureEnv(t)
			fixture.Transports = transports
			appsSaveFixture(t, fixture)
			if err := uninstallApp(Device{Kind: "android", NativeID: "Pixel", Port: 5566}, "com.demo.app", nil); err == nil || !strings.Contains(err.Error(), "transport") {
				t.Fatalf("transport error = %v", err)
			}
			for _, command := range appsCommands(t) {
				if len(command) > 2 && command[1] == "-t" {
					t.Fatalf("accessed unverified transport: %q", command)
				}
			}
		})
	}
}

func TestAppsInventoryIncludesNonRemovablePlatformIDs(t *testing.T) {
	_, fixture := appsFixtureEnv(t)
	fixture.All = "package:android\npackage:com.demo.app\npackage:android\n"
	fixture.System = "package:android\n"
	fixture.IOS = []byte(`<plist><dict><key>single</key><dict><key>ApplicationType</key><string>User</string></dict></dict></plist>`)
	appsSaveFixture(t, fixture)
	android, err := listApps(Device{Kind: "android", NativeID: "Pixel", Port: 5566}, nil)
	if err != nil || len(android) != 2 || android[0].ID != "android" || android[0].Removable || !android[1].Removable {
		t.Fatalf("platform package broke inventory: %v, %v", android, err)
	}
	ios, err := listApps(Device{Kind: "ios", NativeID: "EXACT-UDID"}, nil)
	if err != nil || len(ios) != 1 || ios[0].Removable {
		t.Fatalf("invalid removal ID became actionable: %v, %v", ios, err)
	}
}

func TestAppsAndroidRejectsMalformedPackageOutput(t *testing.T) {
	for _, bad := range []string{"package:com.demo.app;bad\n", "garbage\n", "package:com.demo-app\n"} {
		for _, category := range []string{"all", "system", "user"} {
			t.Run(category+bad, func(t *testing.T) {
				_, fixture := appsFixtureEnv(t)
				switch category {
				case "all":
					fixture.All = bad
				case "system":
					fixture.System = bad
				case "user":
					fixture.User = bad
				}
				appsSaveFixture(t, fixture)
				if err := uninstallApp(Device{Kind: "android", NativeID: "Pixel", Port: 5566}, "com.demo.app", nil); err == nil {
					t.Fatal("accepted unsafe package inventory")
				}
			})
		}
	}
}

func TestAppsFakeFreshInventoryValidationAndEmptyJSON(t *testing.T) {
	root := backendTestEnv(t)
	path := filepath.Join(root, "fake.json")
	t.Setenv("DEVLEASE_FAKE_FILE", path)
	write := func(source string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d := Device{Kind: "ios", NativeID: "PHONE"}
	write(`{"apps":{"PHONE":[{"id":"com.demo.app","name":"Demo","type":"user"},{"id":"com.demo.protected","type":"future"}]}}`)
	apps, err := listApps(d, nil)
	if err != nil || len(apps) != 2 || !apps[0].Removable || apps[1].Removable || apps[1].Type != "unknown" {
		t.Fatalf("apps = %#v, error = %v", apps, err)
	}
	if err := uninstallApp(d, "com.demo.protected", nil); err == nil {
		t.Fatal("accepted unknown type")
	}
	if err := uninstallApp(d, "com.demo.app", nil); err != nil {
		t.Fatal(err)
	}
	if err := uninstallApp(d, "com.demo.app", nil); err == nil {
		t.Fatal("uninstalled an already removed app")
	}
	write(`{}`)
	apps, err = listApps(d, nil)
	encoded, encodeErr := json.Marshal(apps)
	if err != nil || encodeErr != nil || string(encoded) != "[]" {
		t.Fatalf("empty apps = %s, error = %v, encode = %v", encoded, err, encodeErr)
	}
	for _, source := range []string{
		`{"apps":{"PHONE":[{"id":42,"type":"user"}]}}`,
		`{"apps":{"PHONE":[{"id":null,"type":"user"}]}}`,
		`{"apps_error":"inventory failed"}`, `null`,
	} {
		write(source)
		if _, err := listApps(d, nil); err == nil {
			t.Fatalf("accepted invalid fixture %s", source)
		}
	}
	write(`{"apps":{"PHONE":[{"id":"com.duplicate","type":"user"},{"id":"com.duplicate","type":"system"}]}}`)
	if err := uninstallApp(d, "com.duplicate", nil); err == nil {
		t.Fatal("removed an ambiguous target")
	}
	write(`{"apps":{"PHONE":[{"id":"com.demo.app","type":"user"}]},"uninstall_error":"removal failed"}`)
	if err := os.Remove(backendFakeLogPath(path)); err != nil {
		t.Fatal(err)
	}
	if err := uninstallApp(d, "com.demo.app", nil); err == nil || !strings.Contains(err.Error(), "removal failed") {
		t.Fatalf("fake uninstall error = %v", err)
	}
}

func TestAppsIDValidation(t *testing.T) {
	for _, id := range []string{"com.demo.app", "_demo.App_1-2", "a.b", "a." + strings.Repeat("b", 253)} {
		if !validAppID(id) {
			t.Errorf("rejected valid ID %q", id)
		}
	}
	for _, id := range []string{"", "single", ".com.app", "com..app", "com.app.", "-com.app", "com.-app", "com.app;bad", "com.app\n", "com.é", "a." + strings.Repeat("b", 254)} {
		if validAppID(id) {
			t.Errorf("accepted invalid ID %q", id)
		}
	}
}
