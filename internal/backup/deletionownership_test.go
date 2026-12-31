package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dockback/internal/storage"
	"dockback/internal/store"
)

// FIX-010. A delete decides on the backup as the catalog holds it once the delete
// has taken it, not as its caller read it earlier. Retention reads the pin again
// there, and a pin either lands before the delete takes the backup or is refused.

const pruningMessage = "pruning old backup"

// storedArchives puts an archive under every row's key, so a prune has real
// bytes to remove.
func storedArchives(t *testing.T, e *Engine, ids ...string) map[string]string {
	t.Helper()
	keys := map[string]string{}
	for _, id := range ids {
		b, err := e.Store.GetBackup(id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.Storage.Put(context.Background(), b.StorageKey, strings.NewReader("archive of "+id)); err != nil {
			t.Fatal(err)
		}
		keys[id] = b.StorageKey
	}
	return keys
}

func archiveStored(t *testing.T, e *Engine, key string) bool {
	t.Helper()
	_, present, err := e.Storage.Stat(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return present
}

// whenPruning runs act once, at the moment retention has chosen id and is about
// to delete it.
func whenPruning(e *Engine, id string, act func()) *bool {
	ran := false
	e.Log = func(backupID, _, message string) {
		if backupID != id || ran || !strings.Contains(message, pruningMessage) {
			return
		}
		ran = true
		act()
	}
	return &ran
}

func TestRetentionKeepsABackupPinnedAfterItWasChosen(t *testing.T) {
	e := floorCatalog(t, floorRow{id: "older", verified: rowVerified}, floorRow{id: "newer", verified: rowVerified})
	keys := storedArchives(t, e, "older", "newer")
	setGenerations(t, e, "1")
	pinned := whenPruning(e, "older", func() {
		if err := e.SetBackupPin("older", true); err != nil {
			t.Fatalf("a pin before the delete takes the backup must be accepted: %v", err)
		}
	})

	pruned, freed := e.PruneAll(context.Background())

	if !*pinned {
		t.Fatal("the pin never ran, so this proved nothing")
	}
	if pruned != 0 || freed != 0 {
		t.Errorf("pruned %d (%d bytes), want nothing pruned", pruned, freed)
	}
	if !archiveStored(t, e, keys["older"]) {
		t.Error("the pinned backup's archive was deleted")
	}
	row, err := e.Store.GetBackup("older")
	if err != nil || !row.Pinned || row.Status != "success" {
		t.Errorf("the pinned backup must stay listed, pinned and whole: %+v %v", row, err)
	}
}

// deleteHook is a storage folder that runs a callback as each object is deleted:
// the moment a delete holds the backup and is removing its copies.
type deleteHook struct {
	storage.Backend
	onDelete func(key string)
}

func (h deleteHook) Delete(ctx context.Context, key string) error {
	h.onDelete(key)
	return h.Backend.Delete(ctx, key)
}

func TestAPinIsRefusedOnceTheDeleteHoldsTheBackup(t *testing.T) {
	e := floorCatalog(t, floorRow{id: "older", verified: rowVerified}, floorRow{id: "newer", verified: rowVerified})
	keys := storedArchives(t, e, "older", "newer")
	setGenerations(t, e, "1")
	var pinErr error
	attempted := false
	e.Storage = deleteHook{Backend: e.Storage, onDelete: func(key string) {
		if key != keys["older"] || attempted {
			return
		}
		attempted = true
		pinErr = e.SetBackupPin("older", true)
	}}

	pruned, _ := e.PruneAll(context.Background())

	if !attempted {
		t.Fatal("the pin never ran, so this proved nothing")
	}
	if !errors.Is(pinErr, ErrBackupLeaving) {
		t.Errorf("a pin on a backup being deleted must be refused as leaving, got %v", pinErr)
	}
	if pruned != 1 || archiveStored(t, e, keys["older"]) {
		t.Errorf("the delete that already held the backup must finish: pruned %d", pruned)
	}
	if _, err := e.Store.GetBackup("older"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the row must be gone, got %v", err)
	}
}

func TestRetentionKeepsABackupWhoseCopyWasLockedAfterItWasChosen(t *testing.T) {
	e := floorCatalog(t, floorRow{id: "older", verified: rowVerified}, floorRow{id: "newer", verified: rowVerified})
	keys := storedArchives(t, e, "older", "newer")
	setGenerations(t, e, "1")
	locked := Location{Kind: "dest", DestID: "d-locked", Name: "d-locked", Type: "local", Immutable: true, LockUntil: time.Now().Add(time.Hour).Unix()}
	whenPruning(e, "older", func() {
		row, err := e.Store.GetBackup("older")
		if err != nil {
			t.Fatal(err)
		}
		row.LocationsJSON = mustJSON([]Location{localCopy(), locked})
		if err := e.Store.UpdateBackup(row); err != nil {
			t.Fatal(err)
		}
	})

	pruned, _ := e.PruneAll(context.Background())

	row, err := e.Store.GetBackup("older")
	if pruned != 0 || err != nil || row.Status != "success" || !archiveStored(t, e, keys["older"]) {
		t.Errorf("a backup with a newly locked copy must be left whole: pruned %d, row %+v, err %v", pruned, row, err)
	}
}

func TestThePlanKeepsABackupPinnedAfterTheListWasRead(t *testing.T) {
	e := floorCatalog(t, floorRow{id: "older", verified: rowVerified}, floorRow{id: "newer", verified: rowVerified})
	setGenerations(t, e, "1")
	list, err := e.Store.ListBackupsForTarget(floorNode, floorTarget, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.SetBackupPin("older", true); err != nil {
		t.Fatal(err)
	}
	cfg, _ := EffectiveRetentionFor(e.Store, floorNode, floorTarget)

	plan, err := e.PlanRetention(floorNode, floorTarget, list, cfg)

	if err != nil || len(plan.Prune) != 0 || plan.Reasons["older"] != RetainedPinned {
		t.Errorf("the plan must keep the newly pinned backup: prune %d, reasons %v, err %v", len(plan.Prune), plan.Reasons, err)
	}
}

func TestAManualDeleteStillRemovesAPinnedBackup(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	t.Cleanup(func() { st.Close() })
	b := deletionTestBackup(t, e, "kept-forever", []Location{localCopy()})
	if err := e.SetBackupPin(b.ID, true); err != nil {
		t.Fatal(err)
	}

	deletion, err := e.DeleteBackup(context.Background(), b)

	if err != nil || !deletion.Removed || storedLocally(t, e) {
		t.Errorf("an operator may delete a pinned backup: %+v %v", deletion, err)
	}
}

func TestADeleteRemovesACopyThatFinishedAfterItsCallerReadTheRow(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	mirrorDir := t.TempDir()
	lockDest(t, st, key, deletionTestDest, mirrorDir, 0)
	b := deletionTestBackup(t, e, "old", []Location{localCopy()})
	b.ManifestJSON = mustJSON(Manifest{BackupID: b.ID, NodeID: b.NodeID, TargetName: b.TargetName})
	if err := st.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}
	readEarlier, err := st.GetBackup(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.MirrorExisting(ctx, b.ID, []string{deletionTestDest}, true); err != nil {
		t.Fatal(err)
	}
	mirrored := filepath.Join(mirrorDir, lockArchiveKey)
	if _, err := os.Stat(mirrored); err != nil {
		t.Fatalf("the mirror must be stored before the delete: %v", err)
	}

	deletion, err := e.DeleteBackup(ctx, readEarlier)

	if err != nil || !deletion.Removed || len(deletion.Copies) != 2 {
		t.Fatalf("both copies must be deleted and reported: %+v %v", deletion, err)
	}
	if _, err := os.Stat(mirrored); !os.IsNotExist(err) {
		t.Errorf("the mirrored copy is still stored: %v", err)
	}
	if storedLocally(t, e) {
		t.Error("the local copy is still stored")
	}
	if _, err := st.GetBackup(b.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the row must be gone once no copy is left, got %v", err)
	}
}

func TestADeleteKeepsTheRowForANewCopyItCannotReach(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	t.Cleanup(func() { st.Close() })
	b := deletionTestBackup(t, e, "old", []Location{localCopy()})
	readEarlier, err := st.GetBackup(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	// A copy recorded since, at a destination that is not there to ask.
	b.LocationsJSON = mustJSON([]Location{localCopy(), offsiteCopy()})
	if err := st.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}

	deletion, err := e.DeleteBackup(context.Background(), readEarlier)

	if err != nil || deletion.Removed || len(deletion.Kept()) != 1 {
		t.Fatalf("the unreachable copy must keep the backup listed: %+v %v", deletion, err)
	}
	row, err := st.GetBackup(b.ID)
	if err != nil || row.Status != store.BackupStatusDeleting {
		t.Fatalf("the row must wait as deletion incomplete: %+v %v", row, err)
	}
	remaining := e.locations(row)
	if len(remaining) != 1 || remaining[0].DestID != deletionTestDest || remaining[0].NextAttemptAt == 0 {
		t.Errorf("the row must list the copy that is left, with when to try again: %+v", remaining)
	}
	if err := e.SetBackupPin(b.ID, true); !errors.Is(err, ErrBackupLeaving) {
		t.Errorf("a backup whose deletion has started cannot be pinned, got %v", err)
	}
}

func TestADeleteOfARowThatIsGoneSaysSo(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	t.Cleanup(func() { st.Close() })
	b := deletionTestBackup(t, e, "old", []Location{localCopy()})
	if err := st.DeleteBackup(b.ID); err != nil {
		t.Fatal(err)
	}

	deletion, err := e.DeleteBackup(context.Background(), b)

	if !errors.Is(err, store.ErrNotFound) || deletion.Removed {
		t.Errorf("a vanished row must be reported as not found, got %+v %v", deletion, err)
	}
	if !storedLocally(t, e) {
		t.Error("nothing may be deleted for a row the catalog no longer has")
	}
	if err := e.SetBackupPin("never-existed", true); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("pinning a backup that does not exist must say so, got %v", err)
	}
}
