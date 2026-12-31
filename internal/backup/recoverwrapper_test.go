package backup

import (
	"context"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"dockback/internal/storage"
	"dockback/internal/store"
)

const (
	recoverWrapperPath   = "../../scripts/test-recover.sh"
	wrapperPassed        = "RECOVER TEST PASSED"
	wrapperSkippedChain  = "chain case skipped"
	wrapperSaysAmbiguous = "archives match"
	wrapperNode          = "n1"
	olderBackup          = "olderbackup1"
	newerBackup          = "newerbackup1"
)

// copyDestinationOut writes these generations' sidecars and copies everything
// the destination holds into a folder, each file at its own key: the nested
// layout a real destination has, which the offline wrapper is given.
func copyDestinationOut(t *testing.T, e *Engine, generations ...*store.Backup) string {
	t.Helper()
	ctx := context.Background()
	for _, generation := range generations {
		if err := e.writeManifestSidecar(ctx, e.Storage, generation.StorageKey, []byte(generation.ManifestJSON)); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := storage.ListKeys(ctx, e.Storage, "")
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(t.TempDir(), "backups")
	for _, key := range keys {
		stored, getErr := e.Storage.Get(ctx, key)
		if getErr != nil {
			t.Fatal(getErr)
		}
		body, readErr := io.ReadAll(stored)
		stored.Close()
		if readErr != nil {
			t.Fatal(readErr)
		}
		target := filepath.Join(folder, filepath.FromSlash(key))
		if mkErr := os.MkdirAll(filepath.Dir(target), 0o700); mkErr != nil {
			t.Fatal(mkErr)
		}
		if writeErr := os.WriteFile(target, body, 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	return folder
}

// offlineWrapper runs scripts/test-recover.sh on a copied destination.
func offlineWrapper(t *testing.T, e *Engine, folder, filter string, named ...string) (output string, err error) {
	t.Helper()
	wrapper := exec.Command("bash", recoverWrapperPath)
	if filter != "" {
		wrapper.Args = append(wrapper.Args, filter)
	}
	wrapper.Env = append(os.Environ(), "DOCKBACK_ENCRYPTION_KEY="+hex.EncodeToString(e.Key), "E2E_BACKUPS_DIR="+folder)
	wrapper.Env = append(wrapper.Env, named...)
	said, err := wrapper.CombinedOutput()
	return string(said), err
}

func fullBackupOf(t *testing.T, e *Engine, target, id string) *store.Backup {
	t.Helper()
	man := &Manifest{BackupID: id, NodeID: wrapperNode, TargetName: target, Volumes: []VolumeRef{{Destination: "/data", Type: "volume", Name: "data"}}}
	packed, err := TestOnlyPackedBackup(e, man, map[string][]byte{"volumes.tar": volumePayload(t)})
	if err != nil {
		t.Fatal(err)
	}
	return packed
}

// TEST-A: the wrapper took the last path in name order for "the newest
// archive". With an older backup under zulu and a newer one under alpha it
// recovered the older and reported success.
func TestTheOfflineWrapperRecoversTheArchiveItWasGiven(t *testing.T) {
	requireOfflinePrograms(t)
	e := synthEngine(t)
	older := fullBackupOf(t, e, "zulu", olderBackup)
	newer := fullBackupOf(t, e, "alpha", newerBackup)
	folder := copyDestinationOut(t, e, older, newer)

	said, err := offlineWrapper(t, e, folder, "", "E2E_ARCHIVE_KEY="+newer.StorageKey, "E2E_BACKUP_ID="+newer.ID)
	if err != nil || !strings.Contains(said, wrapperPassed) {
		t.Fatalf("the named archive was not recovered: %v\n%s", err, said)
	}
	if !strings.Contains(said, "backup id: "+newer.ID) {
		t.Errorf("the wrapper does not say it recovered %s:\n%s", newer.ID, said)
	}
	if !strings.Contains(said, wrapperSkippedChain) {
		t.Errorf("a full backup's chain case was not reported as skipped:\n%s", said)
	}

	said, err = offlineWrapper(t, e, folder, "", "E2E_ARCHIVE_KEY="+older.StorageKey, "E2E_BACKUP_ID="+newer.ID)
	if err == nil || !strings.Contains(said, "the one meant is "+newer.ID) {
		t.Errorf("an archive that is not the backup meant was accepted: %v\n%s", err, said)
	}

	said, err = offlineWrapper(t, e, folder, "", "E2E_ARCHIVE_KEY=n1/alpha/no-such.dback")
	if err == nil || strings.Contains(said, wrapperPassed) {
		t.Errorf("a key that names no archive was accepted: %v\n%s", err, said)
	}
}

func TestTheOfflineWrapperRefusesToChooseBetweenSeveralArchives(t *testing.T) {
	requireOfflinePrograms(t)
	e := synthEngine(t)
	older := fullBackupOf(t, e, "zulu", olderBackup)
	newer := fullBackupOf(t, e, "alpha", newerBackup)
	sameTarget := fullBackupOf(t, e, "alpha", "alphasecond1")
	folder := copyDestinationOut(t, e, older, newer, sameTarget)

	for what, filter := range map[string]string{"no filter, two targets": "", "a filter that matches two backups of one target": "alpha"} {
		t.Run(what, func(t *testing.T) {
			said, err := offlineWrapper(t, e, folder, filter)
			if err == nil || !strings.Contains(said, wrapperSaysAmbiguous) {
				t.Fatalf("the wrapper chose one of several archives: %v\n%s", err, said)
			}
			if !strings.Contains(said, filepath.Base(newer.StorageKey)) {
				t.Errorf("the refusal does not list the archives it could not choose between:\n%s", said)
			}
		})
	}

	said, err := offlineWrapper(t, e, folder, "zulu")
	if err != nil || !strings.Contains(said, "backup id: "+older.ID) {
		t.Errorf("a filter that matches one archive did not recover it: %v\n%s", err, said)
	}
}

// The chain case looked for the word "incremental" in every sidecar, which a
// sealed sidecar does not show, and handed the tool the root of the copy, where
// it finds no archive: the generations lie in their target's folder.
func TestTheOfflineWrapperPutsTheChainOfADeltaTogether(t *testing.T) {
	requireOfflinePrograms(t)
	for what, sealed := range map[string]bool{"readable sidecars": false, "sealed sidecars": true} {
		t.Run(what, func(t *testing.T) {
			chain := newQuietChain(t)
			if sealed {
				if err := chain.engine.Store.SetSetting(sealManifestsSetting, "true"); err != nil {
					t.Fatal(err)
				}
			}
			folder := copyDestinationOut(t, chain.engine, chain.baseline, chain.quiet, chain.later)

			said, err := offlineWrapper(t, chain.engine, folder, "", "E2E_ARCHIVE_KEY="+chain.later.StorageKey, "E2E_BACKUP_ID="+chain.later.ID)
			if err != nil || !strings.Contains(said, wrapperPassed) {
				t.Fatalf("the delta's chain was not put together: %v\n%s", err, said)
			}
			if strings.Contains(said, wrapperSkippedChain) {
				t.Errorf("the chain case was skipped for a delta:\n%s", said)
			}
			if !strings.Contains(said, "reconstructed 3 generation(s), ending in "+chain.later.ID) {
				t.Errorf("the wrapper does not say which chain it put together:\n%s", said)
			}

			said, err = offlineWrapper(t, chain.engine, folder, "", "E2E_ARCHIVE_KEY="+chain.baseline.StorageKey, "E2E_BACKUP_ID="+chain.baseline.ID)
			if err != nil || !strings.Contains(said, wrapperSkippedChain) {
				t.Errorf("the baseline, which is no delta, was not reported as skipped: %v\n%s", err, said)
			}
		})
	}
}
