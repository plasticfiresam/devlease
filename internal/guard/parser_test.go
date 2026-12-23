package guard

import (
	"strings"
	"testing"
)

func testPool() []Device {
	return []Device{
		{NativeID: "UDID-PAD", Name: "iPad", Kind: "ios"},
		{NativeID: "UDID-PHONE", Name: "iPhone", Kind: "ios", Leased: true, Owned: true},
		{NativeID: "Pixel_8_API_35", Name: "Pixel", Kind: "android", Port: 5554},
	}
}

func TestHookCreationAndLeaseDecisions(t *testing.T) {
	for _, tc := range []struct{ command, reason string }{
		{"xcrun simctl clone X Y", "DIRECT_CREATION_FORBIDDEN"},
		{"avdmanager create avd -n X", "DIRECT_CREATION_FORBIDDEN"},
		{"flutter emulators --create", "DIRECT_CREATION_FORBIDDEN"},
		{"xcrun simctl boot UDID-PAD", "DEVICE_NOT_LEASED"},
		{"adb -s emulator-5554 shell ls", "DEVICE_NOT_LEASED"},
		{"xcrun simctl boot UDID-PHONE", ""},
		{"xcrun simctl shutdown UDID-PAD", "DEVICE_NOT_LEASED"},
		{"devlease run -- sh -c 'adb -s emulator-5554 shell ls'", ""},
		{"/path/devlease run -- xcrun simctl create X Y Z", ""},
		{"echo reboot UDID-PAD", ""},
		{"echo --run UDID-PAD", ""},
	} {
		t.Run(tc.command, func(t *testing.T) {
			got := checkPlan(parseCommand(tc.command), testPool())
			if tc.reason == "" && got != "" || tc.reason != "" && !strings.Contains(got, tc.reason) {
				t.Fatalf("decision = %q; want %q", got, tc.reason)
			}
		})
	}
}

func TestHookPlanPreservesCommandsAfterHarmlessPrefixes(t *testing.T) {
	for _, tc := range []struct {
		command string
		reason  string
	}{
		{"git status && xcrun simctl clone X Y", "DIRECT_CREATION_FORBIDDEN"},
		{"pwd; (adb -s emulator-5554 shell ls)", "DEVICE_NOT_LEASED"},
		{"S=emulator-5554; (true); adb -s \"$S\" shell ls", "DEVICE_NOT_LEASED"},
		{"echo \"$(xcrun simctl clone X Y)\"", "DIRECT_CREATION_FORBIDDEN"},
		{"devlease status | adb -s emulator-5554 shell ls", "DEVICE_NOT_LEASED"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			plan := parseCommand(tc.command)
			if !plan.relevant {
				t.Fatal("device command incorrectly took the fast path")
			}
			if got := checkPlan(plan, testPool()); !strings.Contains(got, tc.reason) {
				t.Fatalf("decision = %q; want %s", got, tc.reason)
			}
		})
	}
}

func TestHookAssignmentsScopesAndComments(t *testing.T) {
	use := `adb -s "$S" shell ls`
	for _, tc := range []struct {
		command string
		blocked bool
	}{
		{`S=emulator-5554; (` + use + `)`, true},
		{`S=emulator-5554; (S=unused); ` + use, true},
		{`(S=emulator-5554); ` + use, false},
		{`S=emulator-5554; S=unused true; ` + use, true},
		{`S=emulator-5554; export S=unused; ` + use, false},
		{`S=emulator-5554; S=unused ` + use, true},
		{`S=emulator-5554; T="${S}"; S=unused; adb -s "$T" shell ls`, true},
		{`S=emulator-5554; T='$S'; S=unused; adb -s "$T" shell ls`, false},
		{"true;# adb -s emulator-5554 shell ls", false},
		{"true;# ignored\nadb -s emulator-5554 shell ls", true},
		{`echo https://example/#docs; adb -s emulator-5554 shell ls`, true},
		{`echo escaped\ #; adb -s emulator-5554 shell ls`, true},
		{`devlease status && adb -s emulator-5554 shell ls`, true},
		{`adb -s emulator-5554 shell ls | devlease status`, true},
	} {
		t.Run(tc.command, func(t *testing.T) {
			if got := checkPlan(parseCommand(tc.command), testPool()); (got != "") != tc.blocked {
				t.Fatalf("decision = %q; blocked = %v", got, tc.blocked)
			}
		})
	}
}

func TestHookLiteralReviewTextDoesNotHideCommands(t *testing.T) {
	text := "Example: `xcrun simctl create X Y Z`"
	for _, prefix := range []string{"glab mr create", "gh pr create"} {
		for _, arg := range []string{"'" + text + "'", "\"$(cat <<'BODY'\n" + text + "\nBODY\n)\"", `"plain text"`} {
			command := prefix + " --description " + arg
			if got := checkPlan(parseCommand(command), nil); got != "" {
				t.Fatalf("literal %q denied: %s", command, got)
			}
			if got := checkPlan(parseCommand(command+" && xcrun simctl clone X Y"), nil); !strings.Contains(got, "DIRECT_CREATION_FORBIDDEN") {
				t.Fatalf("neighbouring command not denied: %q", got)
			}
		}
	}
	for _, command := range []string{
		`glab mr create --description "$(xcrun simctl clone X Y)"`,
		`gh pr create --body "` + "`xcrun simctl clone X Y`" + `"`,
		"glab mr create --description \"$(cat <<BODY\nxcrun simctl create X Y Z\nBODY\n)\"",
		"bash <<'SCRIPT'\nxcrun simctl create X Y Z\nSCRIPT",
		"echo --description 'xcrun simctl create X Y Z'",
	} {
		if got := checkPlan(parseCommand(command), nil); !strings.Contains(got, "DIRECT_CREATION_FORBIDDEN") {
			t.Fatalf("executable or non-review text %q not denied: %q", command, got)
		}
	}
}

func TestHookAcquireHintsAreSafeAndUnambiguous(t *testing.T) {
	for _, id := range []string{"-odd", "Пиксель 8", "AVD name's $(touch INJECTED); `touch ALSO_INJECTED`"} {
		got := checkPlan(parseCommand("adb -s emulator-5554 shell ls"), []Device{{NativeID: id, Name: id, Kind: "android", Port: 5554}})
		if !strings.Contains(got, jsonString(id)) || !strings.Contains(got, "Next: devlease acquire --kind android "+shellQuote("--device="+id)) {
			t.Fatalf("unsafe or missing hint for %q: %s", id, got)
		}
	}
	for _, devices := range [][]Device{
		{{NativeID: "bad\nname", Name: "controls", Kind: "android", Port: 5554}},
		{{NativeID: "first", Name: "one", Kind: "android", Port: 5554}, {NativeID: "second", Name: "first", Kind: "android"}},
		{{NativeID: "first", Name: "shared", Kind: "android", Port: 5554}, {NativeID: "second", Name: "shared", Kind: "android", Port: 5554}},
	} {
		got := checkPlan(parseCommand("adb -s emulator-5554 shell ls"), devices)
		if !strings.Contains(got, "Next: devlease status --json") || strings.Contains(got, "Next: devlease acquire ") {
			t.Fatalf("ambiguous/unsafe hint: %s", got)
		}
	}
	if got := jsonString("Пиксель\n\U00010400"); got != `"\u041f\u0438\u043a\u0441\u0435\u043b\u044c\n\ud801\udc00"` {
		t.Fatalf("Python-compatible escaping = %s", got)
	}
}
