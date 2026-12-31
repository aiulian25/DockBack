package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/klauspost/compress/zstd"

	"dockback/internal/store"
)

// FIX-030: the container configuration a backup was taken with is a member of
// the archive, and is read as one.

const (
	inspectOfTheBackup = `{"Config":{"Env":["APP_KEY=real"]}}`
	fileNamedLikeIt    = `{"Config":{"Env":["APP_KEY=decoy"]}}`
)

// archiveWith stores a backup whose archive holds the given inspect document
// ("" for none) and a volume payload that contains a file of the same name.
func archiveWith(t *testing.T, e *Engine, id, inspect string) *store.Backup {
	t.Helper()
	work := t.TempDir()
	var payload bytes.Buffer
	volume := tar.NewWriter(&payload)
	tarAdd(t, volume, storedInspectMember, []byte(fileNamedLikeIt))
	if err := volume.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, volumesMember), payload.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if inspect != "" {
		if err := os.MkdirAll(filepath.Join(work, "config"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, filepath.FromSlash(storedInspectMember)), []byte(inspect), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	man := &Manifest{
		Version: ManifestVersion, BackupID: id, TargetName: "app", HasConfig: inspect != "",
		KeyFingerprint: e.KeyFP, Format: Format{Algorithm: "zstd", Archive: "tar"},
		Volumes: []VolumeRef{{Destination: "/data", Type: "volume", Name: "data"}},
	}
	key := "node/app/" + id + ".dback"
	cipherSHA, _, err := e.packEncryptStore(context.Background(), work, man, key, "zstd", zstd.SpeedDefault, 0)
	if err != nil {
		t.Fatal(err)
	}
	man.CipherSHA256 = cipherSHA
	row := &store.Backup{ID: id, NodeID: "n1", Status: "success", TargetName: "app", CreatedAt: 1_000_000}
	if err := e.Store.CreateBackup(row); err != nil {
		t.Fatal(err)
	}
	row.CipherSHA256, row.StorageKey = cipherSHA, key
	manifest, _ := json.Marshal(man)
	row.ManifestJSON = string(manifest)
	row.LocationsJSON = mustJSON([]Location{{Kind: "local", Name: "local", Type: "local"}})
	if err := e.Store.UpdateBackup(row); err != nil {
		t.Fatal(err)
	}
	return row
}

func TestTheStoredInspectIsReadFromTheArchiveNotFromTheVolumes(t *testing.T) {
	e := synthEngine(t)
	row := archiveWith(t, e, "inspect00001", inspectOfTheBackup)

	stored, err := e.StoredInspect(context.Background(), row, "")

	if err != nil || string(stored) != inspectOfTheBackup {
		t.Fatalf("stored = %q err = %v, want the archive's own inspect document", stored, err)
	}
	// The volume reader keeps its own meaning: the file of that name inside the
	// captured volume is a volume file, and is what a download of it returns.
	var fromVolume bytes.Buffer
	if err := e.ExtractOne(context.Background(), row, "", storedInspectMember, &fromVolume); err != nil || fromVolume.String() != fileNamedLikeIt {
		t.Errorf("the volume file of the same name: %q err=%v", fromVolume.String(), err)
	}
}

func TestABackupWithoutAnInspectSaysSoAndIsNotAnsweredFromItsVolumes(t *testing.T) {
	e := synthEngine(t)
	row := archiveWith(t, e, "inspect00002", "")

	stored, err := e.StoredInspect(context.Background(), row, "")

	if !errors.Is(err, ErrNoStoredInspect) || stored != nil {
		t.Fatalf("a backup with no inspect document must say so: %q err=%v", stored, err)
	}
}

func TestAnArchiveThatCannotBeReadIsAnErrorNotAnAbsence(t *testing.T) {
	e := synthEngine(t)
	row := archiveWith(t, e, "inspect00003", inspectOfTheBackup)
	row.StorageKey = "node/app/gone.dback"

	_, err := e.StoredInspect(context.Background(), row, "")

	if err == nil || errors.Is(err, ErrNoStoredInspect) {
		t.Fatalf("unreadable is not the same as absent: %v", err)
	}
}

func TestTheStoredInspectIsNotReadWhileTheBackupIsBeingRemoved(t *testing.T) {
	e := synthEngine(t)
	row := archiveWith(t, e, "inspect00004", inspectOfTheBackup)
	release, err := e.leases.remove(row.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	if _, err := e.StoredInspect(context.Background(), row, ""); err == nil {
		t.Error("a read must not start on an archive that is being removed")
	}
}
