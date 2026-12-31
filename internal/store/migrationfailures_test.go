package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// FIX-066. A backfill an upgrade depends on either happens or stops startup with
// a message that says which one. It used to be run and its error discarded, so a
// refused backfill started the app with rows it could not make sense of.

const (
	refuseOperationBackfill = `CREATE TRIGGER refuse_op BEFORE UPDATE OF op_id ON workload_holds BEGIN SELECT RAISE(ABORT, 'refused by the test'); END`
	refuseSessionBackfill   = `CREATE TRIGGER refuse_seen BEFORE UPDATE OF last_seen ON sessions BEGIN SELECT RAISE(ABORT, 'refused by the test'); END`
	refuseClusterSeed       = `CREATE TRIGGER refuse_cluster BEFORE INSERT ON clusters BEGIN SELECT RAISE(ABORT, 'refused by the test'); END`
	legacyHold              = `INSERT INTO workload_holds (id, node_id, container_id, name, kind, state, created_at, op_id) VALUES ('old-op:c1', 'n1', 'c1', 'app', 'stop', 'acquired', 50, '')`
	legacySession           = `INSERT INTO sessions (token, user_id, created_at, expires_at, last_seen) VALUES ('legacy', 1, 100, 9999999999, 0)`
	unseededNode            = `INSERT INTO nodes (id, name, transport, address, cluster, created_at) VALUES ('n9', 'n9', 'local', '', 'lab', 1)`
)

// catalogBeforeUpgrade is a current catalog with rows as an earlier version left
// them and one kind of write refused, closed and ready to be opened.
func catalogBeforeUpgrade(t *testing.T, statements ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "upgrade.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range statements {
		if _, err := st.db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// dropTrigger clears the injected failure, as a fixed disk or table would.
func dropTrigger(t *testing.T, path, name string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DROP TRIGGER ` + name); err != nil {
		t.Fatal(err)
	}
}

func TestARefusedHoldBackfillStopsStartupAndSucceedsOnceItClears(t *testing.T) {
	path := catalogBeforeUpgrade(t, legacyHold, refuseOperationBackfill)

	if st, err := Open(path); err == nil {
		st.Close()
		t.Fatal("startup accepted a migration whose hold backfill was refused")
	} else if !strings.Contains(err.Error(), "recovering the operation of holds") {
		t.Errorf("the error must say which backfill failed: %v", err)
	}

	dropTrigger(t, path, "refuse_op")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("the same catalog must open once the failure clears: %v", err)
	}
	defer st.Close()
	hold, err := st.GetWorkloadHold("old-op:c1")
	if err != nil || hold.OpID != "old-op" || hold.Name != "app" || hold.State != "acquired" {
		t.Errorf("the hold must link back to its operation with nothing lost: %+v %v", hold, err)
	}
}

func TestOtherRefusedBackfillsStopStartupToo(t *testing.T) {
	cases := map[string]struct {
		statements []string
		says       string
	}{
		"existing sessions": {[]string{`INSERT INTO users (id, username, password_hash, created_at) VALUES (1, 'admin', 'x', 1)`, legacySession, refuseSessionBackfill}, "measuring existing sessions"},
		"cluster names":     {[]string{unseededNode, refuseClusterSeed}, "adopting the cluster names"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			path := catalogBeforeUpgrade(t, tc.statements...)
			st, err := Open(path)
			if err == nil {
				st.Close()
				t.Fatal("startup accepted a migration with a refused backfill")
			}
			if !strings.Contains(err.Error(), tc.says) {
				t.Errorf("the error must say which step failed: %v", err)
			}
		})
	}
}

// A catalog with nothing left to migrate opens and reopens untouched.
func TestACurrentCatalogOpensTwiceUnchanged(t *testing.T) {
	path := catalogBeforeUpgrade(t, legacyHold)
	for attempt := 0; attempt < 2; attempt++ {
		st, err := Open(path)
		if err != nil {
			t.Fatalf("open %d: %v", attempt+1, err)
		}
		hold, err := st.GetWorkloadHold("old-op:c1")
		if err != nil || hold.OpID != "old-op" {
			t.Errorf("open %d: the hold changed: %+v %v", attempt+1, hold, err)
		}
		st.Close()
	}
}

// The old drill table is replaced in one step, and an upgraded catalog has the
// per-backup one.
func TestTheOldDrillTableIsReplacedByThePerBackupOne(t *testing.T) {
	path := catalogBeforeUpgrade(t,
		`DROP TABLE restore_drills`,
		`CREATE TABLE restore_drills (node_id TEXT NOT NULL, stack TEXT NOT NULL, ok INTEGER NOT NULL, ran_at INTEGER NOT NULL)`,
		`INSERT INTO restore_drills VALUES ('n1', 'blog', 1, 5)`)

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if st.hasColumn("restore_drills", "stack") || !st.hasColumn("restore_drills", "backup_id") {
		t.Error("the drill table was not re-keyed to one result per backup")
	}
	if err := st.UpsertDrill("b1", true, "clean", 10); err != nil {
		t.Errorf("the re-keyed table must take a result: %v", err)
	}
}
