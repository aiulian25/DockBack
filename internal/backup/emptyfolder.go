package backup

import (
	"context"
	"fmt"

	"dockback/internal/storage"
	"dockback/internal/store"
)

// A send into a folder creates the folders it needs and writes. With the folder's
// drive not mounted that still succeeds, beside the drive and not on it. The
// folder then holds something, so it no longer looks unmounted, and every archive
// recorded on the drive is "not there" and a failed check (standsEmpty). A copy
// being finished would be given up as gone, too. So nothing is sent into a folder
// that holds nothing at all while the catalog records backups in it.
//
// DockBack's own backups folder is held to the same, and a new backup is what
// writes into it. That folder is never quite empty: DockBack makes its own
// folders in it, with the drive or without, and the store looks past those
// (storage.NewLocalWithOwnFolders).
//
// A delete is the other way round: a folder answers the removal of what is not
// there as done, so beside the drive every archive on it would be taken for
// removed and forgotten. A delete keeps such a copy on record (archiveOutOfSight).

const (
	// refusedEmptyFolder is what a copy says when its send was refused for that.
	// An emptied folder and an unmounted one look the same, so it names the way on.
	refusedEmptyFolder = "the folder holds nothing at all, yet the catalog records %d backup(s) in it, so its drive is probably not mounted and nothing was written. If the folder was emptied on purpose, put any file in it and send again"
	// refusedCatalogSilent is what it says when the catalog could not be asked.
	refusedCatalogSilent = "the folder holds nothing at all, and the catalog could not say whether it should, so nothing was written: %v"
	// refusedEmptyBackupsFolder is what a new backup fails with when it was refused
	// for that. A new machine's backups folder under a restored catalog looks the
	// same as an unmounted one, so it names that too.
	refusedEmptyBackupsFolder = "the backups folder holds nothing but DockBack's own folders, yet the catalog records %d backup(s) in it, so its drive is probably not mounted and nothing was written. If it is meant to hold none of them (a new machine, a new drive, or it was emptied on purpose), put any file in it and run the backup again"
	// refusedBackupsCatalogSilent is what it fails with when the catalog could not
	// be asked.
	refusedBackupsCatalogSilent = "the backups folder holds nothing but DockBack's own folders, and the catalog could not say whether it should, so nothing was written: %v"
	// localArchiveOutOfSight is what a send logs when it does not take the local
	// archive for gone.
	localArchiveOutOfSight = "The local archive is not in the backups folder, and that folder holds nothing but DockBack's own folders, so its drive is probably not mounted — not taking the archive for gone; the copy step will report what it finds"
	// archiveNotFoundInEmptyFolder is why a delete keeps a destination's copy on
	// record. "Shows" and not "holds": a folder that cannot say what it holds counts.
	archiveNotFoundInEmptyFolder = "the archive was not found in the folder, and the folder shows nothing at all, so its drive is probably not mounted and the archive is not taken for removed. If the folder was emptied on purpose, put any file in it, or stop tracking this backup"
	// archiveNotFoundInEmptyBackupsFolder is why a delete keeps the local archive on
	// record.
	archiveNotFoundInEmptyBackupsFolder = "the archive was not found in the backups folder, and that folder shows nothing but DockBack's own folders, so its drive is probably not mounted and the archive is not taken for removed. If the folder is meant to hold none of it (a new machine, a new drive, or it was emptied on purpose), put any file in it, or stop tracking this backup"
)

// emptyFolderWording is what is said of an empty folder, for one kind of folder.
type emptyFolderWording struct {
	// recordedInIt takes the number of backups the catalog records in the folder.
	recordedInIt string
	// catalogSilent takes what the catalog failed with.
	catalogSilent string
	// archiveNotFound is why a delete keeps a copy whose archive it did not find.
	archiveNotFound string
}

var (
	ofADestinationFolder = emptyFolderWording{recordedInIt: refusedEmptyFolder, catalogSilent: refusedCatalogSilent, archiveNotFound: archiveNotFoundInEmptyFolder}
	ofTheBackupsFolder   = emptyFolderWording{recordedInIt: refusedEmptyBackupsFolder, catalogSilent: refusedBackupsCatalogSilent, archiveNotFound: archiveNotFoundInEmptyBackupsFolder}
)

// emptyFolderWordingOf picks how an empty folder is spoken of for one copy: the
// local archive is in DockBack's own backups folder, any other in a destination's.
func emptyFolderWordingOf(held Location) emptyFolderWording {
	if matchesSource(held, sourceLocal) {
		return ofTheBackupsFolder
	}
	return ofADestinationFolder
}

// archiveOutOfSight reports whether a delete can say nothing of a copy's archive:
// its store is a folder that stands empty (standsEmpty), and the archive was not
// seen in it. Removing what is not there succeeds, so such a delete would report
// every archive on a drive that is not mounted as removed. A store that is not a
// folder is asked nothing more: what it answers the delete is the answer.
func archiveOutOfSight(ctx context.Context, backend storage.Backend, key string) bool {
	if !standsEmpty(ctx, backend) {
		return false
	}
	_, there, err := backend.Stat(ctx, key)
	return err != nil || !there
}

// emptyFolderRefusal says why a send will not write to a destination: it is a
// folder that holds nothing at all, and the catalog records backups in it. A
// folder that holds anything is written to, and so is one that cannot say what it
// holds, where the write reports what is wrong. A store that is not a folder is
// never refused: an empty bucket is an answer.
func (e *Engine) emptyFolderRefusal(ctx context.Context, backend storage.Backend, destinationID string) (why string, refused bool) {
	recordedOnIt := func() (int, error) { return e.backupsRecordedOn(destinationID) }
	return refusalOfAnEmptyFolder(ctx, backend, recordedOnIt, ofADestinationFolder)
}

// emptyBackupsFolderRefusal says why a new backup will not be written into
// DockBack's own backups folder: it holds nothing but DockBack's own folders, and
// the catalog records backups in it. It is asked before anything of the backup is
// written or captured.
func (e *Engine) emptyBackupsFolderRefusal(ctx context.Context) (why string, refused bool) {
	return refusalOfAnEmptyFolder(ctx, e.Storage, e.localArchivesRecorded, ofTheBackupsFolder)
}

// refusalOfAnEmptyFolder is the rule both share. recordedInIt counts the backups
// the catalog records in the folder, and is asked only of one that holds nothing.
func refusalOfAnEmptyFolder(ctx context.Context, backend storage.Backend, recordedInIt func() (int, error), wording emptyFolderWording) (why string, refused bool) {
	folder, isAFolder := backend.(storage.MountBacked)
	if !isAFolder {
		return "", false
	}
	holdsNothing, err := folder.HoldsNothing(ctx)
	if err != nil || !holdsNothing {
		return "", false
	}
	recorded, err := recordedInIt()
	if err != nil {
		return fmt.Sprintf(wording.catalogSilent, err), true
	}
	if recorded == 0 {
		return "", false
	}
	return fmt.Sprintf(wording.recordedInIt, recorded), true
}

// localArchiveGone reports whether the local archive a send would read is known to
// be gone, which is what lets a send give a copy up for good.
//
// An UNANSWERED stat is not a missing archive (Backend.Stat): a blip on the
// backups volume would otherwise be reported to the operator as their local copy
// having disappeared. "Not there" from a backups folder that stands empty is no
// answer either, for a backup whose local archive is on record (standsEmpty).
// Both are logged and the send carries on: the mirror's own Get is the real test,
// and it fails with the actual reason. A backup adopted from a destination has no
// local archive on record, and that record is the answer whatever the folder holds.
func (e *Engine) localArchiveGone(ctx context.Context, b *store.Backup) bool {
	_, there, err := e.Storage.Stat(ctx, b.StorageKey)
	if err != nil {
		e.logf(b.ID, "WARN", "Could not check the local archive before mirroring (%v) — continuing; the copy step will report any real problem", err)
		return false
	}
	if there {
		return false
	}
	outOfSight := localArchiveRecorded(e.locations(b)) && standsEmpty(ctx, e.Storage)
	if outOfSight {
		e.logf(b.ID, "WARN", localArchiveOutOfSight)
	}
	return !outOfSight
}

// localArchivesRecorded counts the backups whose archive the catalog says the
// backups folder holds.
func (e *Engine) localArchivesRecorded() (int, error) {
	stored, err := e.Store.ListLocationsOfStoredBackups()
	if err != nil {
		return 0, err
	}
	recorded := 0
	for _, locationsJSON := range stored {
		if localArchiveRecorded(storedLocations(locationsJSON)) {
			recorded++
		}
	}
	return recorded, nil
}

// localArchiveRecorded reports whether one of a backup's copies is the local
// archive. A backup adopted from a destination has none.
func localArchiveRecorded(copies []Location) bool {
	for _, held := range copies {
		if matchesSource(held, sourceLocal) {
			return true
		}
	}
	return false
}

// backupsRecordedOn counts the backups whose archive the catalog says a
// destination holds.
func (e *Engine) backupsRecordedOn(destinationID string) (int, error) {
	naming, err := e.Store.ListLocationsNaming(destinationID)
	if err != nil {
		return 0, err
	}
	recorded := 0
	for _, locationsJSON := range naming {
		if archiveRecordedOn(storedLocations(locationsJSON), destinationID) {
			recorded++
		}
	}
	return recorded, nil
}

// archiveRecordedOn reports whether one of a backup's copies is an archive the
// destination was left holding: finished, incomplete, or failed by a check. An
// upload that failed or is still put off left nothing there.
func archiveRecordedOn(copies []Location, destinationID string) bool {
	for _, held := range copies {
		if held.Kind == "dest" && held.DestID == destinationID && !noData(held.Status) {
			return true
		}
	}
	return false
}
