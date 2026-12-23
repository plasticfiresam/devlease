package devlease

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestOwnedGroupsLiteralDirectoryAndDeviceFilter(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "state[old](lease)")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVLEASE_DIR", directory)
	for _, name := range []string{"process-7-a.json", "process-7-b.json", "process-70-c.json", "process-7-a.lock", "other.json"} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(directory, "process-7-directory.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	records, err := ownedGroups(7)
	want := []string{filepath.Join(directory, "process-7-a.json"), filepath.Join(directory, "process-7-b.json")}
	if err != nil || !reflect.DeepEqual(records, want) {
		t.Fatalf("records=%v error=%v, want %v", records, err, want)
	}
	// The discovery path used by release must not overlook a locked record.
	token, err := os.OpenFile(ownedTokenPath(want[0]), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer closeOwnedFile(token)
	if err := unix.Flock(int(token.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if busy, err := ownedBusy(7); err != nil || !busy {
		t.Fatalf("locked ownership under literal directory: busy=%v error=%v", busy, err)
	}
}

func TestOwnedGroupsPropagateDirectoryErrors(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "not-directory")
	if err := os.WriteFile(directory, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVLEASE_DIR", directory)
	if _, err := ownedGroups(7); err == nil {
		t.Fatal("an unreadable registry was reported as empty")
	}
	if _, err := ownedBusy(7); err == nil {
		t.Fatal("an unreadable registry was reported as idle")
	}
	if err := stopOwned(7, time.Now()); err == nil {
		t.Fatal("release silently ignored an unreadable registry")
	}
}

func TestOwnedGroupsAbsentDirectoryIsEmpty(t *testing.T) {
	t.Setenv("DEVLEASE_DIR", filepath.Join(t.TempDir(), "absent"))
	records, err := ownedGroups(7)
	if err != nil || len(records) != 0 {
		t.Fatalf("absent registry: records=%v error=%v", records, err)
	}
}

func TestOwnedFailedCleanupRetainsPublication(t *testing.T) {
	directory := t.TempDir()
	record := filepath.Join(directory, "process-7-owner.json")
	if err := os.WriteFile(record, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A nonempty directory deterministically prevents token-path removal,
	// including when the tests run with permission to bypass mode bits.
	token := ownedTokenPath(record)
	if err := os.Mkdir(token, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(token, "retained"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := forgetOwned(record); err == nil {
		t.Fatal("blocked token cleanup unexpectedly succeeded")
	}
	if _, err := os.Stat(record); err != nil {
		t.Fatalf("failed cleanup lost the published group: %v", err)
	}
}

func TestRunOutcomeJSONPreservesNullableFields(t *testing.T) {
	var outcome RunOutcome
	if err := json.Unmarshal([]byte(`{"reason":"startup-error","exit_code":127,"signal":null,"started_at":null,"runtime_seconds":null}`), &outcome); err != nil {
		t.Fatal(err)
	}
	if outcome.Reason != "startup-error" || outcome.ExitCode == nil || *outcome.ExitCode != 127 || outcome.Signal != nil || outcome.StartedAt != nil || outcome.RuntimeSeconds != nil {
		t.Fatalf("startup outcome lost nullable fields: %+v", outcome)
	}
	encoded, err := json.Marshal(RunOutcome{Reason: "interrupted", ExitCode: intPtr(130), Signal: intPtr(2)})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if string(fields["exit_code"]) != "130" || string(fields["signal"]) != "2" || string(fields["started_at"]) != "null" || string(fields["runtime_seconds"]) != "null" {
		t.Fatalf("observer protocol changed: %s", encoded)
	}
}

func TestOwnedReadOutcomeRejectsWrongFieldTypes(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte(`{"reason":"detached","exit_code":"0"}`)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	process := ownedProcess{result: reader}
	process.readOutcome()
	if process.outcome != nil {
		t.Fatalf("invalid observer result authorized detach: %+v", process.outcome)
	}
	if _, err := reader.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("result descriptor leaked: %v", err)
	}
}
