package api

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dockback/internal/backup"
	"dockback/internal/config"
	"dockback/internal/storage"
	"dockback/internal/store"
)

// DockBack's own backups folder is never empty: startup makes the work folder in
// it, and an app backup makes its own. The store the engine is given has to look
// past both, or a backups drive that is not mounted reads as a folder that holds
// something, and every archive on the drive as gone from it.

const (
	workFolderInBackups     = ".work"
	appBackupMadeSince      = "dockback-app-backup.dbapp"
	archiveInBackups        = "node1/web/2026-01-01_00-00-00_abc.dback"
	archiveOfAnotherBackup  = "node2/db/2026-01-01_00-00-00_other.dback"
	backupOnTheDrive        = "on-the-drive"
	saidOfADriveNotMounted  = "probably not mounted"
	openToItsOwner          = 0o700
	readableByItsOwnerAlone = 0o600
)

// holdingAnotherBackup puts another backup's archive in a backups store. Rows that
// tests record name archives that were never stored, and a folder that holds
// nothing reads as one whose drive is not mounted, where a delete removes nothing.
func holdingAnotherBackup(t *testing.T, backups storage.Backend) storage.Backend {
	t.Helper()
	if _, err := backups.Put(context.Background(), archiveOfAnotherBackup, strings.NewReader("ciphertext")); err != nil {
		t.Fatal(err)
	}
	return backups
}

func TestTheBackupsStoreLooksPastDockBacksOwnFolders(t *testing.T) {
	ctx := context.Background()
	backups := t.TempDir()
	settings := &config.Config{BackupsDir: backups, TmpDir: t.TempDir(), WorkDir: filepath.Join(backups, workFolderInBackups)}
	if err := os.MkdirAll(settings.WorkDir, openToItsOwner); err != nil {
		t.Fatal(err)
	}
	server := &Server{cfg: settings}
	if err := os.MkdirAll(server.appBackupDir(), openToItsOwner); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(server.appBackupDir(), appBackupMadeSince), []byte("app backup"), readableByItsOwnerAlone); err != nil {
		t.Fatal(err)
	}

	backupsStore := mustStorage(settings)
	folder, isAFolder := backupsStore.(storage.MountBacked)
	if !isAFolder {
		t.Fatal("the backups store cannot be asked whether its folder holds anything")
	}

	holdsNothing, err := folder.HoldsNothing(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !holdsNothing {
		t.Error("a backups folder with only DockBack's own folders in it reads as one that holds something")
	}

	if _, err := backupsStore.Put(ctx, archiveInBackups, strings.NewReader("ciphertext")); err != nil {
		t.Fatal(err)
	}
	holdsNothing, err = folder.HoldsNothing(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if holdsNothing {
		t.Error("a backups folder with an archive in it reads as one that holds nothing")
	}
}

// The delete endpoint, on the store the server builds. Without the backups drive a
// delete finds no archive to remove, and a folder answers that as done: the backup
// has to stay listed, and go once the drive is back and the archive with it.
func TestADeleteWithoutTheBackupsDriveStaysListedUntilTheDriveIsBack(t *testing.T) {
	ctx := context.Background()
	backups := t.TempDir()
	settings := &config.Config{BackupsDir: backups, TmpDir: t.TempDir(), WorkDir: filepath.Join(backups, workFolderInBackups)}
	if err := os.MkdirAll(settings.WorkDir, openToItsOwner); err != nil {
		t.Fatal(err)
	}
	catalog := testStore(t)
	backupsStore := mustStorage(settings)
	server := &Server{cfg: settings, store: catalog, locks: newOpLocks(),
		engine: &backup.Engine{Store: catalog, Storage: backupsStore, Log: func(string, string, string) {}}}
	mkStoredRow(t, catalog, backupOnTheDrive, false)
	recorded, err := catalog.GetBackup(backupOnTheDrive)
	if err != nil {
		t.Fatal(err)
	}

	code, reply := requestDelete(t, server, backupOnTheDrive, "")
	if code != http.StatusOK || reply.Status != deleteStatusIncomplete {
		t.Fatalf("a delete without the drive: %d %+v, want 200 incomplete", code, reply)
	}
	if len(reply.Kept) != 1 || !strings.Contains(reply.Kept[0].Detail, saidOfADriveNotMounted) {
		t.Fatalf("the reply must name the local archive and why it is kept: %+v", reply.Kept)
	}
	if backupStatus(t, catalog, backupOnTheDrive) != store.BackupStatusDeleting {
		t.Fatal("the backup must stay listed as being deleted")
	}

	if _, err := backupsStore.Put(ctx, recorded.StorageKey, strings.NewReader("ciphertext")); err != nil {
		t.Fatal(err)
	}
	if code, reply := requestDelete(t, server, backupOnTheDrive, ""); code != http.StatusOK || reply.Status != deleteStatusDeleted {
		t.Fatalf("a delete with the drive back: %d %+v, want 200 deleted", code, reply)
	}
	if backupStatus(t, catalog, backupOnTheDrive) != "" {
		t.Error("the backup is still listed after its archive was removed")
	}
	if _, there, _ := backupsStore.Stat(ctx, recorded.StorageKey); there {
		t.Error("the archive is still on the drive")
	}
}
