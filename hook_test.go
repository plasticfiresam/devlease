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
	for _, command := range []string{"git status", "git status --short", "ls", "go build ./...", "pwd && git diff --stat", "cat 'file with spaces' | wc -l"} {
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
	for _, command := range []string{"xcrun simctl create X Y Z", "adb -s emulator-5554 shell ls", "devlease hook probe"} {
		input := `{"tool_name":"Bash","tool_input":{"command":` + hookJSON(command) + `}}`
		code, stderr := hookTestEvent(t, "pretool", input)
		if code != 0 || !strings.Contains(stderr, "REGISTRY_UNAVAILABLE") || !strings.Contains(stderr, "ordinary commands remain allowed") {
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

func TestHookMalformedInputDoesNotBlockTool(t *testing.T) {
	if code, stderr := hookTestEvent(t, "pretool", "{broken"); code != 0 || !strings.Contains(stderr, "REGISTRY_UNAVAILABLE") {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
}

func TestHookProbeCommandRecognition(t *testing.T) {
	for _, command := range []string{"devlease hook probe", " /path/devlease\thook\nprobe ", "devlease\u2003hook\u2003probe"} {
		if !hookProbeCommand(command) {
			t.Errorf("missed probe %q", command)
		}
	}
	for _, command := range []string{"devlease/ hook probe", "devlease hook probe; ls", "echo devlease hook probe", "devlease hook probe && true"} {
		if hookProbeCommand(command) {
			t.Errorf("false probe %q", command)
		}
	}
}
