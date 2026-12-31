package backup

import "dockback/internal/store"

// SetBackupPin pins or unpins a backup. A pin exempts it from retention, so it
// has to land before a delete takes the backup or be refused: it holds the backup
// as a reader does while it writes, which a delete waits out, and a delete that
// already holds the backup refuses it with ErrBackupLeaving. A backup whose
// deletion has started and left a copy behind cannot be pinned either: part of it
// is already gone. A backup the catalog does not have is store.ErrNotFound.
func (e *Engine) SetBackupPin(id string, pinned bool) error {
	release, err := e.leases.read(readerPin, id)
	if err != nil {
		return err
	}
	defer release()
	current, err := e.Store.GetBackup(id)
	if err != nil {
		return err
	}
	if pinned && current.Status == store.BackupStatusDeleting {
		return ErrBackupLeaving
	}
	return e.Store.SetBackupPin(id, pinned)
}
