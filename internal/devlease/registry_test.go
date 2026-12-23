package devlease

import (
	"context"
	"os/user"
	"path/filepath"
	"testing"
	"time"
)

func TestUnconfiguredRegistryNeverDependsOnWorkingDirectory(t *testing.T) {
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", "")
	t.Setenv("DEVLEASE_DIR", "")
	// Resolve only: never open the user's registry or inspect cache contents.
	for range 2 {
		t.Chdir(t.TempDir())
		if got := stateDir(); got != filepath.Join(current.HomeDir, ".cache", "devlease") {
			t.Fatalf("registry resolved against working directory: %q", got)
		}
		for _, spec := range defaultCacheSpecs() {
			for _, path := range spec.Paths {
				if !filepath.IsAbs(path) {
					t.Fatalf("relative cache: %q", path)
				}
			}
		}
	}
}

func TestRegistryRejectsInvalidRetentionEvenWhenItParsesAsAnInteger(t *testing.T) {
	db := historyTestDB(t)
	historyTestExec(t, db, "INSERT INTO settings(key,value) VALUES('history_retention_days',0)")
	historyTestExec(t, db, `INSERT INTO requests(kind,name,profile,os,holder,reason,status,created_at,decided_at)
		VALUES('ios','old','phone','27','holder','test','rejected',1,2)`)
	if _, err := prune(db, false); err == nil {
		t.Fatal("accepted zero retention")
	}
	if row, err := db.One("SELECT name FROM requests"); err != nil || row.S("name") != "old" {
		t.Fatalf("invalid policy removed history: %v, %v", row, err)
	}
}

func TestRegistryWatchReceivesCommitFromAnotherClient(t *testing.T) {
	db := historyTestDB(t)
	peer, err := openDB(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := peer.Close(); err != nil {
			t.Error(err)
		}
	}()
	w := watchRegistry()
	defer w.close()
	// A real WAL commit must wake the listener even without an acquisition
	// retry, lease deadline or fallback timer. Exercise the event path alone.
	historyTestExec(t, peer, "INSERT INTO settings(key,value) VALUES('limit_ios',3)")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := w.untilChange(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if w.watcher == nil {
		t.Fatal("no active WAL watch: delivery failed")
	}
	if limit, err := db.Cfg("limit_ios"); err != nil || limit != 3 {
		t.Fatalf("limit=%d, error=%v", limit, err)
	}
}
