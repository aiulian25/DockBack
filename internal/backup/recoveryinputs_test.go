package backup

import (
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"dockback/internal/crypto"
)

// FIX-103. The recovery sheets list what a recovery without DockBack needs. Each
// kind of backup is recovered here by the offline tool from exactly those
// inputs, and a current archive copied without its manifest is told what is
// missing instead of being called corrupt.

const (
	sheetFile         = "a.txt"
	sheetContent      = "A1"
	missingManifest   = "no manifest was found beside this archive"
	sealedNeedsMaster = "pass --key as well as --private-key"
	manifestEncrypted = "manifest.encrypt"
)

// recoveryFolder is one backup made by engine e, copied out with whatever
// manifest files it has, as a destination's folder reaches the operator.
func recoveryFolder(t *testing.T, e *Engine) (folder, archive string) {
	t.Helper()
	generation := mkChainGen(t, e, "sheetgen0001", "", "", 0,
		map[string][]byte{sheetFile: []byte(sheetContent)}, nil, idxOf(fe(sheetFile, 2, 100)), nil)
	folder = copyGenerationsOut(t, e, generation)
	return folder, filepath.Join(folder, filepath.Base(generation.StorageKey))
}

func keyFileOf(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "key.txt")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// recoverWith runs the offline tool on archive with the given key arguments and
// returns the recovered tar's listing, the tool's output and its error.
func recoverWith(t *testing.T, archive string, keyArgs ...string) (listing, output string, err error) {
	t.Helper()
	tool, absErr := filepath.Abs(offlineToolPath)
	if absErr != nil {
		t.Fatal(absErr)
	}
	recovered := filepath.Join(t.TempDir(), "recovered.tar")
	run := exec.Command("python3", append([]string{tool, "--in", archive, "--out", recovered}, keyArgs...)...)
	raw, err := run.CombinedOutput()
	if err != nil {
		return "", string(raw), err
	}
	listed, listErr := exec.Command("tar", "-tf", recovered).CombinedOutput()
	if listErr != nil {
		t.Fatalf("the recovered tar does not list: %v\n%s", listErr, listed)
	}
	return string(listed), string(raw), nil
}

func removeManifests(t *testing.T, folder string) {
	t.Helper()
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".manifest.json") {
			if err := os.Remove(filepath.Join(folder, entry.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestAnOrdinaryBackupIsRecoveredFromTheArchiveItsManifestAndTheMasterKey(t *testing.T) {
	requireOfflinePrograms(t)
	for name, sealed := range map[string]string{"a readable manifest": "false", "a sealed manifest": "true"} {
		e := synthEngine(t)
		if err := e.Store.SetSetting(manifestEncrypted, sealed); err != nil {
			t.Fatal(err)
		}
		_, archive := recoveryFolder(t, e)

		listing, output, err := recoverWith(t, archive, "--key", "@"+keyFileOf(t, hex.EncodeToString(e.Key)))

		if err != nil || !strings.Contains(listing, "volumes.tar") {
			t.Errorf("%s: the listed inputs must recover the backup: %v\n%s", name, err, output)
		}
		if strings.Contains(output, missingManifest) {
			t.Errorf("%s: the manifest beside the archive was not found by itself:\n%s", name, output)
		}
	}
}

func TestACurrentArchiveCopiedAloneIsToldItsManifestIsMissing(t *testing.T) {
	requireOfflinePrograms(t)
	e := synthEngine(t)
	folder, archive := recoveryFolder(t, e)
	removeManifests(t, folder)

	_, output, err := recoverWith(t, archive, "--key", "@"+keyFileOf(t, hex.EncodeToString(e.Key)))

	if err == nil {
		t.Fatal("an archive without the manifest that holds its key cannot be recovered")
	}
	if !strings.Contains(output, missingManifest) || !strings.Contains(output, filepath.Base(archive)+".manifest.json") {
		t.Errorf("the failure must say which file is missing, not only that the key is wrong:\n%s", output)
	}
}

func TestAWriteOnlyBackupNeedsItsManifestAndBothKeysWhenTheManifestIsSealed(t *testing.T) {
	requireOfflinePrograms(t)
	pub, priv, err := crypto.NewBackupKeypair()
	if err != nil {
		t.Fatal(err)
	}
	private := "@" + keyFileOf(t, priv)

	readable := synthEngine(t)
	if err := readable.Store.SetSetting(writeOnlyPubSetting, pub); err != nil {
		t.Fatal(err)
	}
	_, archive := recoveryFolder(t, readable)
	if listing, output, err := recoverWith(t, archive, "--private-key", private); err != nil || !strings.Contains(listing, "volumes.tar") {
		t.Errorf("a readable manifest and the private key must recover a write-only backup: %v\n%s", err, output)
	}

	sealed := synthEngine(t)
	for key, value := range map[string]string{writeOnlyPubSetting: pub, manifestEncrypted: "true"} {
		if err := sealed.Store.SetSetting(key, value); err != nil {
			t.Fatal(err)
		}
	}
	_, archive = recoveryFolder(t, sealed)
	if _, output, err := recoverWith(t, archive, "--private-key", private); err == nil || !strings.Contains(output, sealedNeedsMaster) {
		t.Errorf("a sealed manifest needs the master key too, and the tool must say so: %v\n%s", err, output)
	}
	master := "@" + keyFileOf(t, hex.EncodeToString(sealed.Key))
	if listing, output, err := recoverWith(t, archive, "--private-key", private, "--key", master); err != nil || !strings.Contains(listing, "volumes.tar") {
		t.Errorf("with both keys the sealed write-only backup must be recovered: %v\n%s", err, output)
	}
}
