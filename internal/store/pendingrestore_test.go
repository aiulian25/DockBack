package store

import (
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// FIX-020. A restored catalog replaces the live one only when this version is
// known to open it, and the live one is kept until the replacement has opened.
// "It is a SQLite file with the right table names" used to be enough, and a
// database that passed and could not be opened left DockBack unable to start
// with the working catalog already gone.

const (
	markerKey    = "restore-test.marker"
	liveMarker   = "the catalog that was running"
	stagedMarker = "the catalog being restored"
)

// catalogWith creates a catalog at path holding marker, optionally changed by
// statements, and closes it.
func catalogWith(t *testing.T, path, marker string, statements ...string) {
	t.Helper()
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(markerKey, marker); err != nil {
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
}

// markerIn opens the live catalog as the next start would and reads its marker.
func markerIn(t *testing.T, dataDir string) string {
	t.Helper()
	st, err := Open(filepath.Join(dataDir, liveDBName))
	if err != nil {
		t.Fatalf("the live catalog does not open: %v", err)
	}
	defer st.Close()
	marker, err := st.GetSetting(markerKey, "")
	if err != nil {
		t.Fatal(err)
	}
	return marker
}

// dataDirWith is a data directory with a running catalog and a staged restore
// changed by statements.
func dataDirWith(t *testing.T, statements ...string) string {
	t.Helper()
	dataDir := t.TempDir()
	catalogWith(t, filepath.Join(dataDir, liveDBName), liveMarker)
	catalogWith(t, filepath.Join(dataDir, pendingDBName), stagedMarker, statements...)
	return dataDir
}

func leftovers(t *testing.T, dataDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// The audit's fixture and its neighbours: each is a sound SQLite file that
// holds every table by name, and none can be run on.
var incompatibleCatalogs = map[string][]string{
	"a backups table with only an id":          {`DROP TABLE backups`, `CREATE TABLE backups (id TEXT PRIMARY KEY)`},
	"a nodes table without its connection":     {`DROP TABLE nodes`, `CREATE TABLE nodes (id TEXT PRIMARY KEY, name TEXT NOT NULL)`},
	"a settings table without values":          {`DROP TABLE settings`, `CREATE TABLE settings (key TEXT PRIMARY KEY)`},
	"a migration this catalog cannot be given": {refuseOperationBackfill, legacyHold},
}

func TestAnIncompatibleStagedRestoreNeverReplacesTheLiveCatalog(t *testing.T) {
	for name, statements := range incompatibleCatalogs {
		t.Run(name, func(t *testing.T) {
			dataDir := dataDirWith(t, statements...)
			pending := filepath.Join(dataDir, pendingDBName)
			if name != "a settings table without values" {
				if err := ValidateDBFile(pending); err != nil {
					t.Fatalf("the fixture must pass the old check to mean anything: %v", err)
				}
			}

			err := ApplyPendingRestore(dataDir)

			if err == nil || !strings.Contains(err.Error(), "the current database is unchanged") {
				t.Fatalf("the restore must be rejected and say the live catalog is untouched: %v", err)
			}
			if got := markerIn(t, dataDir); got != liveMarker {
				t.Errorf("the live catalog was replaced: marker %q", got)
			}
			if !exists(pending+rejectedSuffix) || exists(pending) {
				t.Errorf("the rejected restore must be set aside, not left to be tried again: %v", leftovers(t, dataDir))
			}
			// Another restart: nothing is retried and the catalog still opens.
			if err := ApplyPendingRestore(dataDir); err != nil {
				t.Errorf("a second start must find nothing to apply: %v", err)
			}
			if got := markerIn(t, dataDir); got != liveMarker {
				t.Errorf("after another restart the live catalog reads %q", got)
			}
		})
	}
}

func TestACompatibleStagedRestoreReplacesTheLiveCatalog(t *testing.T) {
	cases := map[string][]string{
		"the current schema": nil,
		// A catalog from before these columns existed: the open adds them.
		"an earlier schema": {`ALTER TABLE backups DROP COLUMN label`, `ALTER TABLE backups DROP COLUMN duration_ms`, `ALTER TABLE sessions DROP COLUMN user_agent`},
	}
	for name, statements := range cases {
		t.Run(name, func(t *testing.T) {
			dataDir := dataDirWith(t, statements...)

			if err := ApplyPendingRestore(dataDir); err != nil {
				t.Fatalf("a catalog this version can run on must be applied: %v", err)
			}
			if got := markerIn(t, dataDir); got != stagedMarker {
				t.Errorf("the restored catalog is not the live one: marker %q", got)
			}
			if names := leftovers(t, dataDir); len(names) != 1 || names[0] != liveDBName {
				t.Errorf("only the live catalog may remain once the restore has opened: %v", names)
			}
		})
	}
}

func TestCheckCompatibleLeavesTheFileItChecksUntouched(t *testing.T) {
	dataDir := t.TempDir()
	path := filepath.Join(dataDir, "snapshot.db")
	catalogWith(t, path, stagedMarker, `ALTER TABLE backups DROP COLUMN label`)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if err := CheckCompatible(path); err != nil {
		t.Fatalf("an earlier schema is supported: %v", err)
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("the checked file was changed: the check has to run on a copy")
	}
	if names := leftovers(t, dataDir); len(names) != 1 {
		t.Errorf("the throwaway copy was left behind: %v", names)
	}
}

// setAsideByACrash puts dataDir in the state a start leaves when it dies after
// moving the live catalog aside.
func setAsideByACrash(t *testing.T, dataDir string) {
	t.Helper()
	if err := setAside(filepath.Join(dataDir, liveDBName)); err != nil {
		t.Fatal(err)
	}
}

func TestAStartThatDiedBeforeTheReplacementArrivedCarriesOn(t *testing.T) {
	dataDir := dataDirWith(t)
	setAsideByACrash(t, dataDir)

	if err := ApplyPendingRestore(dataDir); err != nil {
		t.Fatalf("the interrupted restore must be finished: %v", err)
	}
	if got := markerIn(t, dataDir); got != stagedMarker {
		t.Errorf("the staged restore must be the live catalog: marker %q", got)
	}
	if names := leftovers(t, dataDir); len(names) != 1 {
		t.Errorf("nothing but the live catalog may remain: %v", names)
	}
}

func TestAStartThatDiedWithNothingStagedPutsTheCatalogBack(t *testing.T) {
	dataDir := t.TempDir()
	catalogWith(t, filepath.Join(dataDir, liveDBName), liveMarker)
	setAsideByACrash(t, dataDir)

	if err := ApplyPendingRestore(dataDir); err != nil {
		t.Fatal(err)
	}
	if got := markerIn(t, dataDir); got != liveMarker {
		t.Errorf("the catalog that was set aside must be back: marker %q", got)
	}
}

// copyOpenCatalog copies a catalog's files while it is open, so the copy's
// write-ahead log still holds what was committed last.
func copyOpenCatalog(t *testing.T, from, to string) {
	t.Helper()
	for _, suffix := range sqliteFileSuffixes {
		source, err := os.Open(from + suffix)
		if err != nil {
			continue
		}
		target, err := os.Create(to + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(target, source); err != nil {
			t.Fatal(err)
		}
		source.Close()
		target.Close()
	}
}

// The catalog set aside comes back with what it had committed but not yet
// folded into its database file: its write-ahead log moves with it.
func TestAnUnconfirmedReplacementThatDoesNotOpenIsRolledBackWithItsLog(t *testing.T) {
	origin := t.TempDir()
	running, err := Open(filepath.Join(origin, liveDBName))
	if err != nil {
		t.Fatal(err)
	}
	if err := running.SetSetting(markerKey, liveMarker); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	copyOpenCatalog(t, filepath.Join(origin, liveDBName), filepath.Join(dataDir, liveDBName))
	running.Close()
	if !exists(filepath.Join(dataDir, liveDBName) + "-wal") {
		t.Skip("this SQLite build had already folded the log into the file, so there is no log to carry")
	}
	setAsideByACrash(t, dataDir)
	// The replacement the dead start had moved into place, which does not open.
	catalogWith(t, filepath.Join(dataDir, liveDBName), stagedMarker, incompatibleCatalogs["a backups table with only an id"]...)

	err = ApplyPendingRestore(dataDir)

	if err == nil || !strings.Contains(err.Error(), "the previous one was put back") {
		t.Fatalf("a replacement that does not open must be taken out and said: %v", err)
	}
	if got := markerIn(t, dataDir); got != liveMarker {
		t.Errorf("the previous catalog must be back with its last committed change: marker %q", got)
	}
	if !exists(filepath.Join(dataDir, pendingDBName) + rejectedSuffix) {
		t.Errorf("the replacement that did not open must be kept as rejected: %v", leftovers(t, dataDir))
	}
}

func TestTheOldCheckStillRefusesWhatIsNotACatalog(t *testing.T) {
	dataDir := t.TempDir()
	catalogWith(t, filepath.Join(dataDir, liveDBName), liveMarker)
	other, err := sql.Open("sqlite", filepath.Join(dataDir, pendingDBName))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(`CREATE TABLE notes (body TEXT)`); err != nil {
		t.Fatal(err)
	}
	other.Close()

	if err := ApplyPendingRestore(dataDir); err == nil {
		t.Fatal("a database that is not a DockBack catalog must be rejected")
	}
	if got := markerIn(t, dataDir); got != liveMarker {
		t.Errorf("the live catalog was replaced: marker %q", got)
	}
}
