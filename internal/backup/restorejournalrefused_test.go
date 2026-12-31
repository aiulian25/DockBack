package backup

import (
	"context"
	"crypto/rand"
	"errors"
	"path/filepath"
	"testing"

	"dockback/internal/storage"
	"dockback/internal/store"
)

const (
	refuseHoldRows  = `CREATE TRIGGER refuse_hold_rows BEFORE INSERT ON workload_holds BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`
	journalCatalog  = "journal.db"
	journaledTarget = "app"
	journalKeyBytes = 32
)

// restoreOnAFakeNode is a real backup of "app" on a node whose daemon is the
// hold tests' stand-in, which records every change it is asked to make, and the
// path of its catalog.
func restoreOnAFakeNode(t *testing.T) (*Engine, *fakeContainers, *store.Backup, string) {
	t.Helper()
	e, fake, _ := holdEngine(t, map[string]map[string]any{journaledTarget: {"Running": true, "Paused": false, "StartedAt": priorStart}})
	path := filepath.Join(t.TempDir(), journalCatalog)
	catalog, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { catalog.Close() })
	destination, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, journalKeyBytes)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	e.Store, e.Storage, e.Key, e.KeyFP, e.WorkDir = catalog, destination, key, KeyFingerprint(key), t.TempDir()
	man := &Manifest{BackupID: "journaled0001", NodeID: "n1", TargetName: journaledTarget, Volumes: []VolumeRef{{Destination: "/data", Type: "volume", Name: "data"}}}
	packed, err := TestOnlyPackedBackup(e, man, map[string][]byte{"volumes.tar": volumePayload(t)})
	if err != nil {
		t.Fatal(err)
	}
	return e, fake, packed, path
}

func restoreInPlace(e *Engine, b *store.Backup) error {
	return e.Restore(context.Background(), RestoreOptions{BackupID: b.ID, NodeID: "n1", TargetID: journaledTarget, Volumes: true})
}

// DBC-003, through Restore itself. The older check looked for the lines of
// restore.go that return on a failed journal write, which says nothing about
// whether they are reached, and breaks on a reformat. Here the catalog refuses
// the journal row and the daemon must be asked to change nothing.
func TestARestoreThatCannotBeJournaledChangesNothingOnTheNode(t *testing.T) {
	e, fake, packed, path := restoreOnAFakeNode(t)
	rejectWrites(t, path, refuseHoldRows)

	err := restoreInPlace(e, packed)

	if !errors.Is(err, ErrHoldNotJournaled) {
		t.Fatalf("the restore did not stop on the journal it could not write: %v", err)
	}
	if len(fake.calls) != 0 {
		t.Errorf("the node was asked to change something with nothing on record: %v", fake.calls)
	}
	if rows := listHolds(t, e); len(rows) != 0 {
		t.Errorf("rows were left in the journal: %+v", rows)
	}
}

// The control: on a catalog that takes the row, the same restore goes on past
// the journal and does ask the node to change something, so the empty list
// above is the refusal's doing and not the fixture's.
func TestTheSameRestoreWithItsJournalWrittenReachesTheNode(t *testing.T) {
	e, fake, packed, _ := restoreOnAFakeNode(t)

	err := restoreInPlace(e, packed)

	if errors.Is(err, ErrHoldNotJournaled) {
		t.Fatalf("the journal was refused on a catalog that should take it: %v", err)
	}
	if len(fake.calls) == 0 {
		t.Errorf("the restore never asked the node for anything, so the test above proves nothing (%v)", err)
	}
}
