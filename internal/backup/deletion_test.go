package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dockback/internal/storage"
	"dockback/internal/store"
)

// DBK-029: a delete may only forget a backup once nothing it names is stored.

const (
	deletionTestNode   = "node1"
	deletionTestTarget = "nginx"
	deletionTestDest   = "d-offsite"
)

// deletionTestBackup stores an archive locally and records it under these
// locations, as a finished backup.
func deletionTestBackup(t *testing.T, e *Engine, id string, locations []Location) *store.Backup {
	t.Helper()
	if _, err := e.Storage.Put(context.Background(), lockArchiveKey, strings.NewReader("ciphertext")); err != nil {
		t.Fatal(err)
	}
	b := &store.Backup{ID: id, NodeID: deletionTestNode, TargetName: deletionTestTarget, Status: "success",
		StorageKey: lockArchiveKey, LocationsJSON: mustJSON(locations), CreatedAt: 1}
	if err := e.Store.CreateBackup(b); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func localCopy() Location { return Location{Kind: "local", Name: "local", Type: "local"} }

func offsiteCopy() Location {
	return Location{Kind: "dest", DestID: deletionTestDest, Name: deletionTestDest, Type: "local"}
}

func storedLocally(t *testing.T, e *Engine) bool {
	t.Helper()
	_, exists, _ := e.Storage.Stat(context.Background(), lockArchiveKey)
	return exists
}

func TestDeleteBackupKeepsTheRowWhileADestinationDoesNotAnswer(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	// The offsite copy's destination is not there to ask.
	b := deletionTestBackup(t, e, "bk-unreachable", []Location{localCopy(), offsiteCopy()})

	deletion, err := e.DeleteBackup(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if deletion.Removed {
		t.Fatal("a backup with a copy that could not be deleted must stay in the catalog")
	}
	if kept := deletion.Kept(); len(kept) != 1 || kept[0].Location != deletionTestDest || kept[0].Outcome != CopyFailed {
		t.Fatalf("kept = %+v, want only the unreachable offsite copy", kept)
	}
	if storedLocally(t, e) {
		t.Fatal("the local copy could be deleted, so it must be gone")
	}
	row, err := st.GetBackup(b.ID)
	if err != nil {
		t.Fatalf("the row must still be there: %v", err)
	}
	if row.Status != store.BackupStatusDeleting {
		t.Fatalf("status = %q, want %q", row.Status, store.BackupStatusDeleting)
	}
	left := e.locations(row)
	if len(left) != 1 || left[0].DestID != deletionTestDest || left[0].DeleteOutcome != CopyFailed || left[0].DeleteDetail == "" {
		t.Fatalf("the row must list only the copy that is left, with why: %+v", left)
	}
	if left[0].Attempts != 1 || left[0].NextAttemptAt <= time.Now().Unix() {
		t.Fatalf("a failed delete must wait before its next try: %+v", left[0])
	}

	// The destination comes back, holding the copy.
	destDir := t.TempDir()
	lockDest(t, st, key, deletionTestDest, destDir, 0)
	dest, err := storage.NewLocal(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dest.Put(ctx, lockArchiveKey, strings.NewReader("ciphertext")); err != nil {
		t.Fatal(err)
	}

	if finished := e.RetryPendingDeletions(ctx, time.Now()); finished != 0 {
		t.Fatal("a delete must not be retried before its wait is over")
	}
	afterWait := time.Unix(left[0].NextAttemptAt, 0).Add(time.Second)
	if finished := e.RetryPendingDeletions(ctx, afterWait); finished != 1 {
		t.Fatalf("finished = %d, want the one pending delete", finished)
	}
	if _, err := st.GetBackup(b.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("once its last copy is gone the row must go too, got %v", err)
	}
	if _, exists, _ := dest.Stat(ctx, lockArchiveKey); exists {
		t.Fatal("the retried delete must have removed the offsite copy")
	}
}

func TestDeleteBackupKeepsTheRowUnderALiveLock(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	destDir := t.TempDir()
	lockDest(t, st, key, deletionTestDest, destDir, 0)
	dest, err := storage.NewLocal(destDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{lockArchiveKey, lockArchiveKey + ".manifest.json"} {
		if _, err := dest.Put(ctx, name, strings.NewReader("stored")); err != nil {
			t.Fatal(err)
		}
	}
	lockEnds := time.Now().Add(30 * 24 * time.Hour).Unix()
	locked := offsiteCopy()
	locked.Immutable, locked.LockUntil = true, lockEnds
	b := deletionTestBackup(t, e, "bk-locked", []Location{localCopy(), locked})

	deletion, err := e.DeleteBackup(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if deletion.Removed {
		t.Fatal("a backup with a locked copy must stay in the catalog")
	}
	row, _ := st.GetBackup(b.ID)
	left := e.locations(row)
	if len(left) != 1 || left[0].DeleteOutcome != CopyLocked || left[0].NextAttemptAt != lockEnds {
		t.Fatalf("the locked copy must stay listed and wait for its lock to end: %+v", left)
	}
	for _, name := range []string{lockArchiveKey, lockArchiveKey + ".manifest.json"} {
		if _, exists, _ := dest.Stat(ctx, name); !exists {
			t.Fatalf("%s must survive: a copy that stays keeps the files that describe it", name)
		}
	}
	if finished := e.RetryPendingDeletions(ctx, time.Now()); finished != 0 {
		t.Fatal("a locked copy must not be retried while its lock runs")
	}

	// The lock runs out.
	left[0].LockUntil = time.Now().Add(-time.Hour).Unix()
	left[0].NextAttemptAt = left[0].LockUntil
	row.LocationsJSON = mustJSON(left)
	if err := st.UpdateBackup(row); err != nil {
		t.Fatal(err)
	}
	if finished := e.RetryPendingDeletions(ctx, time.Now()); finished != 1 {
		t.Fatalf("finished = %d, want the delete completed once the lock ended", finished)
	}
	if _, err := st.GetBackup(b.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the row must be gone, got %v", err)
	}
	if _, exists, _ := dest.Stat(ctx, lockArchiveKey); exists {
		t.Fatal("the copy must be gone once its lock has ended")
	}
}

func TestDeleteBackupIsRefusedWhileTheTargetIsOnHold(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	ctx := context.Background()
	b := deletionTestBackup(t, e, "bk-held", []Location{localCopy()})
	if err := st.SetSetting(RetentionHoldKey(deletionTestNode, deletionTestTarget), "mass-change|1"); err != nil {
		t.Fatal(err)
	}

	if _, err := e.DeleteBackup(ctx, b); !errors.Is(err, ErrTargetHeld) {
		t.Fatalf("err = %v, want ErrTargetHeld", err)
	}
	if row, err := st.GetBackup(b.ID); err != nil || row.Status != "success" {
		t.Fatalf("a refused delete must leave the row as it was: %+v %v", row, err)
	}
	if !storedLocally(t, e) {
		t.Fatal("a refused delete must not touch the archive")
	}
	if held := HeldTargets(st, deletionTestNode); len(held) != 1 || held[0] != deletionTestTarget {
		t.Fatalf("held targets = %v", held)
	}

	// Cleared, the same delete goes through.
	if err := st.DeleteSetting(RetentionHoldKey(deletionTestNode, deletionTestTarget)); err != nil {
		t.Fatal(err)
	}
	deletion, err := e.DeleteBackup(ctx, b)
	if err != nil || !deletion.Removed {
		t.Fatalf("deletion = %+v, err = %v, want the backup removed", deletion, err)
	}
}

// A backup that never stored anything (it failed early) has no copy to remove, and
// an empty storage key must never be handed to a backend as something to delete.
func TestDeleteBackupThatStoredNothingLeavesTheCatalog(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	b := &store.Backup{ID: "bk-empty", NodeID: deletionTestNode, TargetName: deletionTestTarget, Status: "failed", CreatedAt: 1}
	if err := st.CreateBackup(b); err != nil {
		t.Fatal(err)
	}
	deletion, err := e.DeleteBackup(context.Background(), b)
	if err != nil || !deletion.Removed {
		t.Fatalf("deletion = %+v, err = %v, want the row removed", deletion, err)
	}
	if _, err := st.GetBackup(b.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the row must be gone, got %v", err)
	}
}

// A backup that is being deleted is not a recovery point: nothing that counts or
// protects successful backups may see it, or it would take a kept backup's place.
func TestADeletingBackupIsNotCountedAsABackup(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	b := deletionTestBackup(t, e, "bk-pending", []Location{localCopy(), offsiteCopy()})
	if _, err := e.DeleteBackup(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	parents, err := st.BackupParentMap(deletionTestNode, deletionTestTarget)
	if err != nil || len(parents) != 0 {
		t.Fatalf("parent map = %v, err = %v", parents, err)
	}
	awaitingOffsite, err := st.ListOffsitePending(store.BackupCursor{}, offsiteDrainPage, chainManifestFields)
	if err != nil || len(awaitingOffsite) != 0 {
		t.Fatalf("a deleting backup must not be queued for upload: %v %v", awaitingOffsite, err)
	}
	pending, err := st.ListBackupsDeleting()
	if err != nil || len(pending) != 1 || pending[0].ID != b.ID {
		t.Fatalf("pending deletions = %v, err = %v", pending, err)
	}
}

// ADV-03: an upload or a run holds a backup's row for minutes and saves it when it
// ends. That save must not undo a delete, and must not pass in silence.

func TestAStaleSaveCannotUndoADelete(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	b := deletionTestBackup(t, e, "bk-stale", []Location{localCopy(), offsiteCopy()})
	stale, err := st.GetBackup(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.DeleteBackup(context.Background(), b); err != nil {
		t.Fatal(err)
	}

	if err := st.UpdateBackup(stale); !errors.Is(err, store.ErrBackupNotSaved) {
		t.Fatalf("a stale save over a backup being deleted: err = %v, want ErrBackupNotSaved", err)
	}
	row, err := st.GetBackup(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != store.BackupStatusDeleting || len(e.locations(row)) != 1 {
		t.Fatalf("the row must still be the delete's: status %q, locations %s", row.Status, row.LocationsJSON)
	}
}

func TestASaveOfADeletedBackupSaysSo(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	b := deletionTestBackup(t, e, "bk-gone", []Location{localCopy()})
	stale, _ := st.GetBackup(b.ID)
	if deletion, err := e.DeleteBackup(context.Background(), b); err != nil || !deletion.Removed {
		t.Fatalf("setup: %+v %v", deletion, err)
	}
	if err := st.UpdateBackup(stale); !errors.Is(err, store.ErrBackupNotSaved) {
		t.Fatalf("saving a deleted backup: err = %v, want ErrBackupNotSaved", err)
	}
}

func TestDeleteWaitsForAnUploadAndForAnotherDelete(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	ctx := context.Background()
	b := deletionTestBackup(t, e, "bk-busy", []Location{localCopy()})

	uploadDone, err := e.leases.read(readerMirror, b.ID) // an automatic offsite upload is running
	if err != nil {
		t.Fatal(err)
	}
	var inUse *BackupInUseError
	if _, err := e.DeleteBackup(ctx, b); !errors.Is(err, ErrBackupBusy) || !errors.As(err, &inUse) || inUse.Reader != readerMirror {
		t.Fatalf("delete during an upload: err = %v, want ErrBackupBusy naming the upload", err)
	}
	uploadDone()

	deleteDone, err := e.leases.remove(b.ID) // another delete of the same backup is running
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.DeleteBackup(ctx, b); !errors.Is(err, ErrBackupBusy) {
		t.Fatalf("a second delete at once: err = %v, want ErrBackupBusy", err)
	}
	if _, err := e.MirrorExisting(ctx, b.ID, nil, true); !errors.Is(err, ErrMirrorBusy) {
		t.Fatalf("an upload starting under a delete: err = %v, want ErrMirrorBusy", err)
	}
	deleteDone()

	if row, err := st.GetBackup(b.ID); err != nil || row.Status != "success" || !storedLocally(t, e) {
		t.Fatalf("every refused delete must leave the backup untouched: %+v %v", row, err)
	}
	if deletion, err := e.DeleteBackup(ctx, b); err != nil || !deletion.Removed {
		t.Fatalf("once nothing else holds it the delete must go through: %+v %v", deletion, err)
	}
	if again, err := e.leases.remove(b.ID); err != nil {
		t.Fatalf("a finished delete must release its claim: %v", err)
	} else {
		again()
	}
}

// ADV-04: a running backup's job would go on writing an archive nothing records.
func TestARunningBackupCannotBeDeleted(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	running := &store.Backup{ID: "bk-running", NodeID: deletionTestNode, TargetName: deletionTestTarget, Status: backupStatusRunning, CreatedAt: 1}
	if err := st.CreateBackup(running); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DeleteBackup(context.Background(), running); !errors.Is(err, ErrBackupRunning) {
		t.Fatalf("err = %v, want ErrBackupRunning", err)
	}
	if _, err := st.GetBackup(running.ID); err != nil {
		t.Fatalf("the running backup's row must stay: %v", err)
	}
}

// A copy that stays must keep the files that describe it: when the archive cannot
// be removed, its manifest beside it is left alone too (ADV-07 had no test for it).
// The archive here is a folder with something in it, which refuses removal on its
// own while the manifest next to it could be deleted, so only the rule keeps it.
func TestACopyThatStaysKeepsItsManifest(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	destDir := t.TempDir()
	lockDest(t, st, key, deletionTestDest, destDir, 0)
	dest, err := storage.NewLocal(destDir)
	if err != nil {
		t.Fatal(err)
	}
	manifest := lockArchiveKey + ".manifest.json"
	for _, name := range []string{lockArchiveKey + "/blocks-removal", manifest} {
		if _, err := dest.Put(ctx, name, strings.NewReader("stored")); err != nil {
			t.Fatal(err)
		}
	}

	b := deletionTestBackup(t, e, "bk-refused", []Location{offsiteCopy()})
	deletion, err := e.DeleteBackup(ctx, b)
	if err != nil || deletion.Removed {
		t.Fatalf("the delete must be incomplete: %+v %v", deletion, err)
	}
	if kept := deletion.Kept(); len(kept) != 1 || kept[0].Outcome != CopyFailed {
		t.Fatalf("kept = %+v, want the one copy whose archive refused removal", kept)
	}
	if _, exists, _ := dest.Stat(ctx, manifest); !exists {
		t.Fatal("the manifest of a copy that stays must not be deleted")
	}
}

// ADV-10: the callers that ask "are there any backups" must not be told yes by one
// that is only waiting for its last copy to be deleted.
func TestABackupBeingDeletedIsNotCountedAsOne(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	b := deletionTestBackup(t, e, "bk-counted", []Location{localCopy(), offsiteCopy()})
	if before, err := st.CountBackups(); err != nil || before != 1 {
		t.Fatalf("before the delete: %d %v, want 1", before, err)
	}
	if _, err := e.DeleteBackup(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	if after, err := st.CountBackups(); err != nil || after != 0 {
		t.Fatalf("while it is being deleted: %d %v, want 0", after, err)
	}
}

// DBC-005: whatever reads an archive and whatever removes it share one claim.

const (
	// sharedClaimWait is how long a test waits for a reader to reach its next open.
	sharedClaimWait = 10 * time.Second
	// The chain these tests read: one file lives only in the baseline.
	baselineOnlyFile    = "kept.txt"
	baselineOnlyContent = "K1"
	chainTestNode       = "n1"
	chainTestContainer  = "app"
	stopChainContainer  = "stop " + chainTestContainer
)

// pausedOpens stands in front of a backend and holds every open of an object until
// the test lets it through, so a test can act between two opens of one archive.
type pausedOpens struct {
	storage.Backend
	arrived chan string
	resume  chan struct{}
	passing atomic.Bool
}

func pauseOpens(e *Engine) *pausedOpens {
	opens := &pausedOpens{Backend: e.Storage, arrived: make(chan string), resume: make(chan struct{})}
	e.Storage = opens
	return opens
}

func (p *pausedOpens) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if !p.passing.Load() {
		p.arrived <- key
		<-p.resume
	}
	return p.Backend.Get(ctx, key)
}

// awaitOpen waits until a reader is about to open an object.
func (p *pausedOpens) awaitOpen(t *testing.T) {
	t.Helper()
	select {
	case <-p.arrived:
	case <-time.After(sharedClaimWait):
		t.Fatal("no reader opened an archive")
	}
}

func (p *pausedOpens) letThrough() { p.resume <- struct{}{} }

// stopPausing lets the waiting open through, and every later one.
func (p *pausedOpens) stopPausing() {
	p.passing.Store(true)
	p.resume <- struct{}{}
}

// readableBackup stores an archive under its own key and records it as a finished
// backup made at createdAt, built on parentID when that is set.
func readableBackup(t *testing.T, e *Engine, id, parentID string, createdAt int64) *store.Backup {
	t.Helper()
	key := deletionTestNode + "/" + deletionTestTarget + "/" + id + ".dback"
	if _, err := e.Storage.Put(context.Background(), key, strings.NewReader("ciphertext of "+id)); err != nil {
		t.Fatal(err)
	}
	manifest := Manifest{BackupID: id, Incremental: parentID != "", Parent: parentID}
	b := &store.Backup{ID: id, NodeID: deletionTestNode, TargetName: deletionTestTarget, Status: "success",
		StorageKey: key, ManifestJSON: mustJSON(manifest), LocationsJSON: mustJSON([]Location{localCopy()}), CreatedAt: createdAt}
	if err := e.Store.CreateBackup(b); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// untouched says whether a backup is still a finished one with its archive stored.
func untouched(t *testing.T, e *Engine, b *store.Backup) bool {
	t.Helper()
	row, err := e.Store.GetBackup(b.ID)
	if err != nil || row.Status != "success" {
		return false
	}
	_, exists, _ := e.Storage.Stat(context.Background(), b.StorageKey)
	return exists
}

func gone(t *testing.T, e *Engine, b *store.Backup) bool {
	t.Helper()
	_, err := e.Store.GetBackup(b.ID)
	return errors.Is(err, store.ErrNotFound)
}

// chainWithAFileOnlyInItsBaseline is a full and a delta over it. Reading
// baselineOnlyFile from the delta opens the delta first and finds it in the full.
func chainWithAFileOnlyInItsBaseline(t *testing.T, e *Engine) (full, delta *store.Backup) {
	t.Helper()
	full = mkChainGen(t, e, "leasefull001", "", "", 0,
		map[string][]byte{baselineOnlyFile: []byte(baselineOnlyContent), "b.txt": []byte("B1")}, nil,
		idxOf(fe(baselineOnlyFile, 2, 100), fe("b.txt", 2, 100)), nil)
	delta = mkChainGen(t, e, "leasedelta01", full.ID, full.CipherSHA256, 1,
		map[string][]byte{"b.txt": []byte("B2")}, nil,
		idxOf(fe(baselineOnlyFile, 2, 100), fe("b.txt", 2, 200)), nil)
	return full, delta
}

// engineWithARunningContainer is an engine that stores real archives and whose node
// is a fake daemon running chainTestContainer.
func engineWithARunningContainer(t *testing.T) (*Engine, *fakeContainers) {
	t.Helper()
	e, daemon, _ := holdEngine(t, map[string]map[string]any{chainTestContainer: {"Running": true, "StartedAt": priorStart}})
	local, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	e.Storage, e.Key, e.KeyFP, e.WorkDir = local, key, KeyFingerprint(key), t.TempDir()
	return e, daemon
}

func restoreVolumesOf(b *store.Backup) RestoreOptions {
	return RestoreOptions{BackupID: b.ID, NodeID: chainTestNode, TargetID: chainTestContainer, Volumes: true}
}

// A read checks the archive in one open and reads it in another. A delete landing
// between the two takes away the copy the check has just passed.
func TestADeleteCannotLandBetweenAReadersCheckAndItsReopen(t *testing.T) {
	e, b := archiveWithPayload(t, []byte("payload"))
	ctx := context.Background()
	opens := pauseOpens(e)
	var downloaded bytes.Buffer
	finished := make(chan error, 1)
	go func() { finished <- e.DecryptTo(ctx, b.ID, &downloaded) }()

	opens.awaitOpen(t) // the integrity check
	opens.letThrough()
	opens.awaitOpen(t) // the reopen: checked, and not yet read
	_, deleteErr := e.DeleteBackup(ctx, b)
	opens.stopPausing()

	if !errors.Is(deleteErr, ErrBackupBusy) {
		t.Errorf("a delete between a reader's check and its reopen: err = %v, want ErrBackupBusy", deleteErr)
	}
	if err := <-finished; err != nil {
		t.Fatalf("the download must read the copy it checked: %v", err)
	}
	if downloaded.Len() == 0 {
		t.Fatal("the download wrote nothing")
	}
	if deletion, err := e.DeleteBackup(ctx, b); err != nil || !deletion.Removed {
		t.Fatalf("once the reader is done the delete must go through: %+v %v", deletion, err)
	}
}

func TestReadersShareABackupAndADeleteWaitsForTheLastOfThem(t *testing.T) {
	e, _, _, _ := lockTestEngine(t)
	ctx := context.Background()
	b := deletionTestBackup(t, e, "bk-shared", []Location{localCopy()})

	first, err := e.openVerified(ctx, b, "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.openVerified(ctx, b, "")
	if err != nil {
		t.Fatalf("a second reader must be admitted beside the first: %v", err)
	}
	if _, err := e.DeleteBackup(ctx, b); !errors.Is(err, ErrBackupBusy) {
		t.Fatalf("a delete under two readers: err = %v, want ErrBackupBusy", err)
	}
	first.Close()
	if _, err := e.DeleteBackup(ctx, b); !errors.Is(err, ErrBackupBusy) {
		t.Fatalf("a delete under the reader that is left: err = %v, want ErrBackupBusy", err)
	}
	if !untouched(t, e, b) {
		t.Fatal("every refused delete must leave the backup as it was")
	}
	second.Close()
	if deletion, err := e.DeleteBackup(ctx, b); err != nil || !deletion.Removed {
		t.Fatalf("once the last reader is done the delete must go through: %+v %v", deletion, err)
	}
}

// A file read from a delta walks down its chain, so the generations under it are in
// use from the moment the read starts, not from when it reaches them.
func TestADeleteOfAGenerationAFileReadStillNeedsIsRefused(t *testing.T) {
	e := synthEngine(t)
	full, delta := chainWithAFileOnlyInItsBaseline(t, e)
	ctx := context.Background()
	opens := pauseOpens(e)
	var file bytes.Buffer
	finished := make(chan error, 1)
	go func() { finished <- e.ExtractOne(ctx, delta, "", baselineOnlyFile, &file) }()

	opens.awaitOpen(t) // the delta, which does not hold the file
	_, deleteErr := e.DeleteBackup(ctx, full)
	opens.stopPausing()

	if !errors.Is(deleteErr, ErrBackupBusy) {
		t.Errorf("a delete of the baseline under a read of its delta: err = %v, want ErrBackupBusy", deleteErr)
	}
	if err := <-finished; err != nil {
		t.Fatalf("the read must reach the baseline it started with: %v", err)
	}
	if file.String() != baselineOnlyContent {
		t.Fatalf("read %q, want %q", file.String(), baselineOnlyContent)
	}
}

func TestRetentionDoesNotPruneABackupThatIsBeingRead(t *testing.T) {
	e, _, _, _ := lockTestEngine(t)
	ctx := context.Background()
	old := readableBackup(t, e, "bk-old", "", 1000)
	readableBackup(t, e, "bk-new", "", 2000)
	keepNewest := RetentionConfig{Generations: 1}

	reader, err := e.openVerified(ctx, old, "")
	if err != nil {
		t.Fatal(err)
	}
	e.enforceRetention(ctx, deletionTestNode, deletionTestTarget, keepNewest)
	if !untouched(t, e, old) {
		t.Error("a backup that is being read must outlive the prune as it was")
	}
	reader.Close()
	e.enforceRetention(ctx, deletionTestNode, deletionTestTarget, keepNewest)
	if !gone(t, e, old) {
		t.Fatal("the next prune must take it once nothing reads it")
	}
}

// A delta that could not be pruned still needs what it is built on.
func TestRetentionLeavesABaselineWhoseDeltaCouldNotBePruned(t *testing.T) {
	e, _, _, _ := lockTestEngine(t)
	ctx := context.Background()
	baseline := readableBackup(t, e, "bk-baseline", "", 1000)
	delta := readableBackup(t, e, "bk-delta", baseline.ID, 2000)
	readableBackup(t, e, "bk-fresh", "", 3000)
	keepNewest := RetentionConfig{Generations: 1}

	reader, err := e.openVerified(ctx, delta, "")
	if err != nil {
		t.Fatal(err)
	}
	e.enforceRetention(ctx, deletionTestNode, deletionTestTarget, keepNewest)
	if !untouched(t, e, delta) || !untouched(t, e, baseline) {
		t.Error("a delta that is being read, and the baseline under it, must both outlive the prune")
	}
	reader.Close()
	e.enforceRetention(ctx, deletionTestNode, deletionTestTarget, keepNewest)
	if !gone(t, e, delta) || !gone(t, e, baseline) {
		t.Fatal("the next prune must take the delta and then its baseline")
	}
}

// The retry of an unfinished delete is a delete like any other: it waits for a
// reader, and what it could not do stays on record.
func TestAnUnfinishedDeleteWaitsForAReaderAndStaysOnRecord(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	b := deletionTestBackup(t, e, "bk-read-late", []Location{localCopy(), offsiteCopy()})
	if deletion, err := e.DeleteBackup(ctx, b); err != nil || deletion.Removed {
		t.Fatalf("setup: the offsite copy must outlive the first delete: %+v %v", deletion, err)
	}
	destDir := t.TempDir()
	lockDest(t, st, key, deletionTestDest, destDir, 0)
	dest, err := storage.NewLocal(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dest.Put(ctx, lockArchiveKey, strings.NewReader("ciphertext")); err != nil {
		t.Fatal(err)
	}
	unfinished, err := st.GetBackup(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	afterWait := time.Unix(e.locations(unfinished)[0].NextAttemptAt, 0).Add(time.Second)

	reader, err := e.openVerified(ctx, unfinished, "")
	if err != nil {
		t.Fatalf("the copy that is left must still be readable: %v", err)
	}
	if finished := e.RetryPendingDeletions(ctx, afterWait); finished != 0 {
		t.Errorf("a retried delete under a reader finished %d backup(s), want none", finished)
	}
	row, err := st.GetBackup(b.ID)
	if err != nil || row.Status != store.BackupStatusDeleting {
		t.Fatalf("the unfinished delete must stay on record: %+v %v", row, err)
	}
	if _, exists, _ := dest.Stat(ctx, lockArchiveKey); !exists {
		t.Error("the copy being read must still be stored")
	}
	reader.Close()
	if finished := e.RetryPendingDeletions(ctx, afterWait); finished != 1 {
		t.Fatalf("finished = %d, want the delete that was waiting for the reader", finished)
	}
}

// A restore of a delta lays every generation down in turn. One that is not there
// has to be found out before the container is touched, not after it is stopped.
func TestARestoreMissingAGenerationTouchesNothing(t *testing.T) {
	e, daemon := engineWithARunningContainer(t)
	full, delta := chainWithAFileOnlyInItsBaseline(t, e)
	if err := e.Store.DeleteBackup(full.ID); err != nil {
		t.Fatal(err)
	}

	if err := e.Restore(context.Background(), restoreVolumesOf(delta)); err == nil {
		t.Fatal("a restore whose baseline is not in the catalog must fail")
	}
	if len(daemon.calls) != 0 {
		t.Fatalf("the container must not be touched by a restore that cannot finish: %v", daemon.calls)
	}
	if holds := listHolds(t, e); len(holds) != 0 {
		t.Fatalf("a restore that never started must leave no journal entry: %+v", holds)
	}
}

func TestARestoreClaimsItsWholeChainBeforeItTouchesTheContainer(t *testing.T) {
	e, daemon := engineWithARunningContainer(t)
	full, delta := chainWithAFileOnlyInItsBaseline(t, e)
	ctx := context.Background()
	// The restore ends at its first destructive call, which is all this needs.
	daemon.refuse = map[string]bool{"stop": true}
	var deltaErr, baselineErr error
	daemon.onPost = func(call string) {
		if call != stopChainContainer {
			return
		}
		_, deltaErr = e.DeleteBackup(ctx, delta)
		_, baselineErr = e.DeleteBackup(ctx, full)
	}

	_ = e.Restore(ctx, restoreVolumesOf(delta))

	if !slices.Contains(daemon.calls, stopChainContainer) {
		t.Fatalf("setup: the restore never reached the container: %v", daemon.calls)
	}
	if !errors.Is(deltaErr, ErrBackupBusy) {
		t.Errorf("a delete of the backup being restored: err = %v, want ErrBackupBusy", deltaErr)
	}
	if !errors.Is(baselineErr, ErrBackupBusy) {
		t.Errorf("a delete of the baseline under it: err = %v, want ErrBackupBusy", baselineErr)
	}
	for _, generation := range []*store.Backup{delta, full} {
		if deletion, err := e.DeleteBackup(ctx, generation); err != nil || !deletion.Removed {
			t.Fatalf("once the restore has returned, %s must be deletable: %+v %v", generation.ID, deletion, err)
		}
	}
}
