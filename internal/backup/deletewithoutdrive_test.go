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

// A delete asks a folder to remove an archive, and a folder whose drive is not
// mounted answers that there is nothing to remove. The delete took that for
// removed, and the catalog forgot an archive that is still on the drive. These
// tests hold a delete to keeping such a copy on record until the drive is back,
// and to taking "not there" at its word from a folder that holds anything else.

const (
	saidOfAnArchiveADeleteDidNotFind = "is not taken for removed"
	saidOfTheBackupsFolder           = "backups folder"
	keepOnlyTheNewest                = 1
)

var errFolderDidNotAnswer = errors.New("the folder did not answer")

// leftByADelete is the one copy a backup still lists after a delete kept it.
func leftByADelete(t *testing.T, e *Engine, st *store.Store, backupID string) Location {
	t.Helper()
	row, err := st.GetBackup(backupID)
	if err != nil {
		t.Fatalf("the backup must still be on record: %v", err)
	}
	if row.Status != store.BackupStatusDeleting {
		t.Fatalf("status = %q, want %q", row.Status, store.BackupStatusDeleting)
	}
	left := e.locations(row)
	if len(left) != 1 {
		t.Fatalf("the record must list only the copy that is left: %+v", left)
	}
	return left[0]
}

func afterItsWait(left Location) time.Time {
	return time.Unix(left.NextAttemptAt, 0).Add(time.Second)
}

func offTheRecord(t *testing.T, st *store.Store, backupID string) bool {
	t.Helper()
	_, err := st.GetBackup(backupID)
	return errors.Is(err, store.ErrNotFound)
}

// keptForItsFolder reports whether a copy outlived a delete because its archive
// was not found in a folder that stands empty.
func keptForItsFolder(left Location) bool {
	return left.DeleteOutcome == CopyFailed && strings.Contains(left.DeleteDetail, saidOfAnArchiveADeleteDidNotFind)
}

func putAFileInFolder(t *testing.T, folder string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(folder, fileAnOwnerPutThere), nil, readableByItsOwner); err != nil {
		t.Fatal(err)
	}
}

func TestADeleteWithoutTheBackupsDriveDoesNotForgetTheLocalArchive(t *testing.T) {
	inUse := newBackupsFolderInUse(t)
	e, st := inUse.engine, inUse.store
	ctx := context.Background()
	mountAgain := inUse.startWithoutTheDrive(t)

	deletion, err := e.DeleteBackup(ctx, inUse.heldBackup(t))
	if err != nil {
		t.Fatal(err)
	}
	if deletion.Removed {
		t.Fatal("the backup was forgotten while its archive is on a drive that is not mounted")
	}
	left := leftByADelete(t, e, st, heldBackupID)
	if !matchesSource(left, sourceLocal) || !keptForItsFolder(left) || !strings.Contains(left.DeleteDetail, saidOfTheBackupsFolder) {
		t.Fatalf("the local archive must stay on record, with why: %+v", left)
	}

	if finished := e.RetryPendingDeletions(ctx, afterItsWait(left)); finished != 0 {
		t.Fatalf("the drive is still not mounted, and %d delete(s) finished", finished)
	}
	stillLeft := leftByADelete(t, e, st, heldBackupID)

	mountAgain()
	if !onDisk(inUse.folder, heldArchiveKey) {
		t.Fatal("the test is void: the drive does not hold the archive")
	}
	if finished := e.RetryPendingDeletions(ctx, afterItsWait(stillLeft)); finished != 1 {
		t.Fatalf("with the drive back the delete finishes, got %d", finished)
	}
	if onDisk(inUse.folder, heldArchiveKey) {
		t.Error("the archive is still on the drive")
	}
	if !offTheRecord(t, st, heldBackupID) {
		t.Error("the backup is still on record after its last copy went")
	}
}

// Retention deletes the way a person does, so a prune keeps what it could not see.
func TestAPruneWithoutTheBackupsDriveDoesNotForgetWhatItCouldNotSee(t *testing.T) {
	inUse := newBackupsFolderInUse(t)
	e, st := inUse.engine, inUse.store
	ctx := context.Background()
	addGeneration(t, e, st, drainGeneration{id: nextBackupID, archiveKey: nextArchiveKey, createdAt: nextBackupMadeAt, locations: []Location{localOnly()}})
	mountAgain := inUse.startWithoutTheDrive(t)

	e.enforceRetention(ctx, deletionTestNode, deletionTestTarget, RetentionConfig{Generations: keepOnlyTheNewest})

	left := leftByADelete(t, e, st, heldBackupID)
	if !matchesSource(left, sourceLocal) || !keptForItsFolder(left) {
		t.Fatalf("the pruned backup's local archive must stay on record, with why: %+v", left)
	}

	mountAgain()
	if !onDisk(inUse.folder, heldArchiveKey) || !onDisk(inUse.folder, nextArchiveKey) {
		t.Fatal("the test is void: the drive does not hold both archives")
	}
	if finished := e.RetryPendingDeletions(ctx, afterItsWait(left)); finished != 1 {
		t.Fatalf("with the drive back the prune finishes, got %d", finished)
	}
	if onDisk(inUse.folder, heldArchiveKey) {
		t.Error("the pruned archive is still on the drive")
	}
	if !onDisk(inUse.folder, nextArchiveKey) {
		t.Error("the newest backup's archive was removed")
	}
}

// The folder holds a file DockBack did not put there, so an archive that is not in
// it is gone, and the delete has nothing left to remove: as it always was.
func TestADeleteFromABackupsFolderThatHoldsAFileTakesAMissingArchiveForGone(t *testing.T) {
	inUse := newBackupsFolderInUse(t)
	inUse.startWithoutTheDrive(t)
	inUse.putAFileIn(t)

	deletion, err := inUse.engine.DeleteBackup(context.Background(), inUse.heldBackup(t))
	if err != nil {
		t.Fatal(err)
	}
	if !deletion.Removed || !offTheRecord(t, inUse.store, heldBackupID) {
		t.Fatalf("a folder that holds a file is taken at its word, got %+v", deletion)
	}
}

func TestADeleteWithoutTheBackupsDriveStillRemovesTheCopyItReaches(t *testing.T) {
	inUse := newBackupsFolderInUse(t)
	e, st := inUse.engine, inUse.store
	ctx := context.Background()
	destinationDir := inUse.stillToBeSent(t)
	if ran := e.DrainOffsite(ctx, time.Now()); ran != 1 || !onDisk(destinationDir, heldArchiveKey) {
		t.Fatalf("the fixture needs a copy the destination holds: ran %d", ran)
	}
	inUse.startWithoutTheDrive(t)

	deletion, err := e.DeleteBackup(ctx, inUse.heldBackup(t))
	if err != nil {
		t.Fatal(err)
	}
	if deletion.Removed {
		t.Fatal("the backup was forgotten while its local archive is on a drive that is not mounted")
	}
	if onDisk(destinationDir, heldArchiveKey) {
		t.Error("the copy on the destination could be removed, and is still there")
	}
	if left := leftByADelete(t, e, st, heldBackupID); !matchesSource(left, sourceLocal) || !keptForItsFolder(left) {
		t.Fatalf("only the local archive must stay on record, with why: %+v", left)
	}
}

func TestADeleteDoesNotForgetACopyOnAFolderDestinationWhoseDriveIsNotMounted(t *testing.T) {
	inUse := newFolderInUse(t)
	e, st := inUse.engine, inUse.store
	ctx := context.Background()
	held, err := st.GetBackup(heldBackupID)
	if err != nil {
		t.Fatal(err)
	}
	mountAgain := unmount(t, inUse.folder)

	deletion, err := e.DeleteBackup(ctx, held)
	if err != nil {
		t.Fatal(err)
	}
	if deletion.Removed {
		t.Fatal("the backup was forgotten while a copy of it is on a drive that is not mounted")
	}
	if _, there, _ := e.Storage.Stat(ctx, heldArchiveKey); there {
		t.Error("the local archive could be removed, and is still there")
	}
	left := leftByADelete(t, e, st, heldBackupID)
	if left.DestID != folderDestinationID || !keptForItsFolder(left) || strings.Contains(left.DeleteDetail, saidOfTheBackupsFolder) {
		t.Fatalf("the destination's copy must stay on record, with why: %+v", left)
	}

	mountAgain()
	if !onDisk(inUse.folder, heldArchiveKey) {
		t.Fatal("the test is void: the drive does not hold the archive")
	}
	if finished := e.RetryPendingDeletions(ctx, afterItsWait(left)); finished != 1 {
		t.Fatalf("with the drive back the delete finishes, got %d", finished)
	}
	if onDisk(inUse.folder, heldArchiveKey) {
		t.Error("the archive is still on the destination's drive")
	}
	if !offTheRecord(t, st, heldBackupID) {
		t.Error("the backup is still on record after its last copy went")
	}
}

func TestADeleteFromAFolderDestinationThatHoldsAFileTakesAMissingArchiveForGone(t *testing.T) {
	inUse := newFolderInUse(t)
	held, err := inUse.store.GetBackup(heldBackupID)
	if err != nil {
		t.Fatal(err)
	}
	unmount(t, inUse.folder)
	putAFileInFolder(t, inUse.folder)

	deletion, err := inUse.engine.DeleteBackup(context.Background(), held)
	if err != nil {
		t.Fatal(err)
	}
	if !deletion.Removed || !offTheRecord(t, inUse.store, heldBackupID) {
		t.Fatalf("a folder that holds a file is taken at its word, got %+v", deletion)
	}
}

// notAFolder is a store that cannot say whether it holds nothing, as an object
// store cannot: what it answers about an archive is the answer.
type notAFolder struct{ storage.Backend }

// folderThatCannotSay is a folder that fails when asked what it holds.
type folderThatCannotSay struct{ *storage.Local }

func (folderThatCannotSay) HoldsNothing(context.Context) (bool, error) {
	return false, errFolderDidNotAnswer
}

// folderThatCannotBeAsked is a folder that fails when asked about an archive.
type folderThatCannotBeAsked struct{ *storage.Local }

func (folderThatCannotBeAsked) Stat(context.Context, string) (int64, bool, error) {
	return 0, false, errFolderDidNotAnswer
}

func folderHolding(t *testing.T, keys ...string) *storage.Local {
	t.Helper()
	folder, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hold(t, folder, keys...)
	return folder
}

// backupsFolderHolding is DockBack's own backups folder, with its work folder in
// it, holding the named keys besides.
func backupsFolderHolding(t *testing.T, keys ...string) *storage.Local {
	t.Helper()
	root := t.TempDir()
	folder, err := storage.NewLocalWithOwnFolders(root, ownWorkFolder, ownAppBackupsFolder)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ownWorkFolder), openToItsOwner); err != nil {
		t.Fatal(err)
	}
	hold(t, folder, keys...)
	return folder
}

func hold(t *testing.T, folder *storage.Local, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if _, err := folder.Put(context.Background(), key, strings.NewReader("held")); err != nil {
			t.Fatal(err)
		}
	}
}

func folderThatIsGone(t *testing.T) *storage.Local {
	t.Helper()
	root := filepath.Join(t.TempDir(), "gone")
	folder, err := storage.NewLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	return folder
}

func TestWhenADeleteTakesAnArchiveForRemoved(t *testing.T) {
	cases := []struct {
		name  string
		store func(*testing.T) storage.Backend
		want  string
	}{
		{"a folder that holds the archive", func(t *testing.T) storage.Backend { return folderHolding(t, heldArchiveKey) }, CopyRemoved},
		{"a folder that holds another backup's archive and not this one", func(t *testing.T) storage.Backend { return folderHolding(t, anotherBackupsArchiveKey) }, CopyRemoved},
		{"a folder that holds nothing at all", func(t *testing.T) storage.Backend { return folderHolding(t) }, CopyFailed},
		{"a folder that is gone", func(t *testing.T) storage.Backend { return folderThatIsGone(t) }, CopyFailed},
		{"a backups folder that holds only DockBack's own folders", func(t *testing.T) storage.Backend { return backupsFolderHolding(t) }, CopyFailed},
		{"a backups folder that holds a file beside its own folders", func(t *testing.T) storage.Backend { return backupsFolderHolding(t, fileAnOwnerPutThere) }, CopyRemoved},
		{"a backups folder that holds the archive beside its own folders", func(t *testing.T) storage.Backend { return backupsFolderHolding(t, heldArchiveKey) }, CopyRemoved},
		{"a store that is not a folder, and holds nothing", func(t *testing.T) storage.Backend { return notAFolder{folderHolding(t)} }, CopyRemoved},
		{"a folder that cannot say what it holds, without the archive", func(t *testing.T) storage.Backend {
			return folderThatCannotSay{folderHolding(t, anotherBackupsArchiveKey)}
		}, CopyFailed},
		{"a folder that cannot say what it holds, with the archive", func(t *testing.T) storage.Backend {
			return folderThatCannotSay{folderHolding(t, heldArchiveKey)}
		}, CopyRemoved},
		{"a folder that holds nothing and cannot be asked about the archive", func(t *testing.T) storage.Backend {
			return folderThatCannotBeAsked{folderHolding(t)}
		}, CopyFailed},
		{"a folder that holds another archive and cannot be asked about this one", func(t *testing.T) storage.Backend {
			return folderThatCannotBeAsked{folderHolding(t, anotherBackupsArchiveKey)}
		}, CopyRemoved},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			copyStore := c.store(t)

			deletion := deleteCopy(ctx, copyStore, localOnly(), heldArchiveKey)

			if deletion.Outcome != c.want {
				t.Fatalf("outcome = %q (%s), want %q", deletion.Outcome, deletion.Detail, c.want)
			}
			if deletion.Outcome == CopyFailed && !strings.Contains(deletion.Detail, saidOfAnArchiveADeleteDidNotFind) {
				t.Errorf("a copy kept for its folder must say so, got %q", deletion.Detail)
			}
		})
	}
}
