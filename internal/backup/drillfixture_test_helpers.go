//go:build testhooks

package backup

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/klauspost/compress/zstd"

	"dockback/internal/store"
)

const (
	testOnlyAlgorithm   = "zstd"
	testOnlyRunning     = "running"
	testOnlyMemberMode  = 0o600
	testOnlyFolderMode  = 0o700
	testOnlyLocalCopies = `[{"kind":"local","name":"local","type":"local"}]`
)

// TestOnlyPackedBackup packs a real, encrypted archive holding exactly these
// members (named as a capture stages them in its work folder: "volumes.tar",
// "bind-files/0", "inspect.json") and records it in the catalog under man.
// For a test in another package that needs a backup a drill can open.
func TestOnlyPackedBackup(e *Engine, man *Manifest, members map[string][]byte) (*store.Backup, error) {
	work, err := os.MkdirTemp(e.WorkDir, "packed-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	for name, content := range members {
		staged := filepath.Join(work, name)
		if err := os.MkdirAll(filepath.Dir(staged), testOnlyFolderMode); err != nil {
			return nil, err
		}
		if err := os.WriteFile(staged, content, testOnlyMemberMode); err != nil {
			return nil, err
		}
	}
	man.Version = ManifestVersion
	man.KeyFingerprint = e.KeyFP
	man.Format = Format{Algorithm: testOnlyAlgorithm, Archive: "tar"}
	storageKey := man.NodeID + "/" + man.TargetName + "/" + man.BackupID + ".dback"
	cipherSHA, _, err := e.packEncryptStore(context.Background(), work, man, storageKey, testOnlyAlgorithm, zstd.SpeedDefault, 0)
	if err != nil {
		return nil, err
	}
	man.CipherSHA256 = cipherSHA
	recorded, err := json.Marshal(man)
	if err != nil {
		return nil, err
	}
	row := &store.Backup{ID: man.BackupID, NodeID: man.NodeID, Stack: man.Stack, Status: testOnlyRunning, TargetName: man.TargetName}
	if err := e.Store.CreateBackup(row); err != nil {
		return nil, err
	}
	capture := store.BackupCapture{
		CipherSHA256: cipherSHA, StorageKey: storageKey, ManifestJSON: string(recorded), LocationsJSON: testOnlyLocalCopies,
	}
	if err := e.Store.PublishBackupCapture(man.BackupID, capture); err != nil {
		return nil, err
	}
	return e.Store.GetBackup(man.BackupID)
}
