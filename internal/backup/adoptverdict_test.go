package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"dockback/internal/crypto"
	"dockback/internal/storage"
	"dockback/internal/store"
)

// A backup adopted from a destination has no local archive: the copy on that
// destination is all of it. A check of that copy used to be recorded on the copy
// and nowhere else, so the backup stayed "unverified" whatever the check found
// (DP-1), and everything that reads the backup's own verdict went on treating it
// as never read: the list, the grade, retention, a critical container's recovery
// point. These tests hold such a check to being the backup's verdict, and a check
// of any other copy to not being one.

const (
	adoptedBackupID   = "bk-adopted"
	adoptedDestID     = "d-adopted"
	adoptedNodeID     = "node1"
	adoptedTargetName = "web"
	adoptedArchiveKey = adoptedNodeID + "/" + adoptedTargetName + "/2026-01-01_00-00-00_adopted.dback"
	adoptedCreatedAt  = "2026-01-01T00:00:00Z"
	secondDestID      = "d-second"
)

// adoptedBackup is a backup whose real archive and envelope are on a destination
// and nowhere else, taken up by a catalog that did not hold it.
type adoptedBackup struct {
	engine      *Engine
	destination storage.Backend
	destDir     string
	ciphertext  []byte
}

func newAdoptedBackup(t *testing.T) *adoptedBackup {
	t.Helper()
	return newAdoptedBackupHolding(t, smallestArchive)
}

// newAdoptedBackupHolding is newAdoptedBackup with an archive of the caller's contents.
func newAdoptedBackupHolding(t *testing.T, contents archiveContents) *adoptedBackup {
	t.Helper()
	e, st, masterKey, _ := lockTestEngine(t)
	ctx := context.Background()
	adopted := &adoptedBackup{engine: e, destDir: t.TempDir()}
	sealDest(t, st, masterKey, adoptedDestID, adopted.destDir, "false")
	destination, err := storage.NewLocalFromConfig(map[string]string{"path": adopted.destDir})
	if err != nil {
		t.Fatal(err)
	}
	adopted.destination = destination

	dataKey, err := crypto.NewDataKey()
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := crypto.WrapKey(dataKey, masterKey)
	if err != nil {
		t.Fatal(err)
	}
	adopted.ciphertext = sealedArchiveHolding(t, dataKey, contents)
	cipherSHA, err := crypto.CipherSHA256(bytes.NewReader(adopted.ciphertext))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(Manifest{
		Version: ManifestVersion, BackupID: adoptedBackupID, NodeID: adoptedNodeID, TargetName: adoptedTargetName,
		CreatedAt: adoptedCreatedAt, Format: Format{Encryption: "AES-256-GCM (DBACKv1 chunked)", Archive: "tar", Algorithm: contents.algorithm},
		Volumes: []VolumeRef{{Destination: "/data"}}, WrappedKey: wrapped, CipherSHA256: cipherSHA,
		KeyFingerprint: KeyFingerprint(masterKey),
	})
	if err != nil {
		t.Fatal(err)
	}
	adopted.storeArchive(t, adopted.ciphertext)
	if err := e.writeManifestSidecarSealed(ctx, destination, adoptedArchiveKey, manifest, false); err != nil {
		t.Fatal(err)
	}

	adoption, err := e.AdoptFromBackend(ctx, destination, adoptedDestID, adoptedDestID, "local")
	if err != nil || adoption.Adopted != 1 {
		t.Fatalf("the fixture is void: adopted %d, skipped %+v, error %v", adoption.Adopted, adoption.Skipped, err)
	}
	return adopted
}

func (a *adoptedBackup) storeArchive(t *testing.T, body []byte) {
	t.Helper()
	if _, err := a.destination.Put(context.Background(), adoptedArchiveKey, bytes.NewReader(body)); err != nil {
		t.Fatal(err)
	}
}

func (a *adoptedBackup) loseItsEnvelope(t *testing.T) {
	t.Helper()
	for _, suffix := range []string{sidecarManifest, sidecarSignature} {
		if err := os.Remove(filepath.Join(a.destDir, adoptedArchiveKey+suffix)); err != nil {
			t.Fatal(err)
		}
	}
}

func (a *adoptedBackup) row(t *testing.T) *store.Backup {
	t.Helper()
	row, err := a.engine.Store.GetBackup(adoptedBackupID)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// revise changes the backup's catalog row as change says and saves it.
func (a *adoptedBackup) revise(t *testing.T, change func(row *store.Backup)) {
	t.Helper()
	row := a.row(t)
	change(row)
	if err := a.engine.Store.UpdateBackup(row); err != nil {
		t.Fatal(err)
	}
}

func (a *adoptedBackup) copyOnRecord(t *testing.T) Location {
	t.Helper()
	return copyOn(t, a.engine, a.engine.Store, adoptedBackupID, adoptedDestID)
}

func (a *adoptedBackup) checkItsCopy(t *testing.T) *VerificationReport {
	t.Helper()
	return a.engine.Scrub(context.Background(), a.row(t), adoptedDestID)
}

// passedItsCheck checks the copy and fails the test unless the archive was read
// through and every check passed.
func (a *adoptedBackup) passedItsCheck(t *testing.T) {
	t.Helper()
	report := a.checkItsCopy(t)
	if !report.OK || !report.readTheContents() {
		t.Fatalf("the test is void: the copy did not pass its check: %s", report.Summary())
	}
}

func passedOnRecord(copyOnRecord Location) bool {
	return copyOnRecord.VerifyOK != nil && *copyOnRecord.VerifyOK
}

func TestAnAdoptedBackupIsVerifiedOnceItsOnlyCopyPassesACheck(t *testing.T) {
	adopted := newAdoptedBackup(t)
	if asAdopted := adopted.row(t); asAdopted.Verified == verifiedOK || asAdopted.LastVerifiedAt != 0 {
		t.Fatalf("the fixture is void: adopted as %q, last verified at %d", asAdopted.Verified, asAdopted.LastVerifiedAt)
	}

	adopted.passedItsCheck(t)

	checked := adopted.row(t)
	if checked.Verified != verifiedOK {
		t.Errorf("its only copy passed the check, and the backup is still called %q", checked.Verified)
	}
	if checked.LastVerifiedAt == 0 {
		t.Error("the backup has no last-verified time, which is what a Verify & restore waits for")
	}
	onRecord := &VerificationReport{}
	if err := unmarshal(checked.VerificationJSON, onRecord); err != nil || !onRecord.readTheContents() {
		t.Errorf("the catalog does not hold the report that says the archive was read through: %q (%v)", checked.VerificationJSON, err)
	}
	if !passedOnRecord(adopted.copyOnRecord(t)) {
		t.Errorf("the copy itself is not recorded as passed: %+v", adopted.copyOnRecord(t))
	}
}

func TestAnAdoptedBackupsVerdictFollowsTheLatestCheckOfItsCopy(t *testing.T) {
	adopted := newAdoptedBackup(t)
	adopted.passedItsCheck(t)

	damaged := bytes.Clone(adopted.ciphertext)
	damaged[len(damaged)/2] ^= 0xff
	adopted.storeArchive(t, damaged)
	if report := adopted.checkItsCopy(t); report.OK {
		t.Fatal("the test is void: a damaged archive passed its check")
	}
	if rotted := adopted.row(t); rotted.Verified != verifiedFailed {
		t.Fatalf("its only copy failed the check, and the backup is called %q", rotted.Verified)
	}

	adopted.storeArchive(t, adopted.ciphertext)
	adopted.passedItsCheck(t)
	if sound := adopted.row(t); sound.Verified != verifiedOK {
		t.Errorf("its only copy passed again, and the backup is called %q", sound.Verified)
	}
}

// A copy that could not be read at all is a failed check, as it is for a local
// archive: the verdict says what the last check found, and the next one that reads
// the copy puts it right.
func TestAnAdoptedBackupWhoseCopyCannotBeReadIsCalledFailed(t *testing.T) {
	adopted := newAdoptedBackup(t)
	adopted.passedItsCheck(t)
	if err := os.Remove(filepath.Join(adopted.destDir, adoptedArchiveKey)); err != nil {
		t.Fatal(err)
	}

	report := adopted.checkItsCopy(t)

	if outcomeOf(report, checkCiphertextReadable) != "failed" {
		t.Fatalf("the test is void: want a check that could not read the archive, got %s", report.Summary())
	}
	if unread := adopted.row(t); unread.Verified != verifiedFailed {
		t.Errorf("its only copy could not be read, and the backup is still called %q", unread.Verified)
	}
}

func TestAMissingEnvelopeIsNotHeldAgainstAnAdoptedBackupsArchive(t *testing.T) {
	adopted := newAdoptedBackup(t)
	adopted.loseItsEnvelope(t)

	report := adopted.checkItsCopy(t)

	if report.OK || outcomeOf(report, replicaEnvelopeCheck) != "failed" || !report.readTheContents() {
		t.Fatalf("the test is void: want a check that read the archive and missed only its envelope, got %s", report.Summary())
	}
	if checked := adopted.row(t); checked.Verified != verifiedOK {
		t.Errorf("the archive read back intact, and the backup is called %q for an envelope that is recorded on its copy", checked.Verified)
	}
	onRecord := adopted.copyOnRecord(t)
	if onRecord.Status != LocationIncomplete || passedOnRecord(onRecord) {
		t.Errorf("the copy must still say its envelope is missing: %+v", onRecord)
	}
}

func TestACheckOfAnOffsiteCopyIsNoVerdictOnABackupWithALocalArchive(t *testing.T) {
	adopted := newAdoptedBackup(t)
	adopted.revise(t, func(row *store.Backup) {
		row.LocationsJSON = mustJSON([]Location{localCopy(), adopted.copyOnRecord(t)})
		row.Verified = verifiedFailed
	})

	adopted.passedItsCheck(t)

	checked := adopted.row(t)
	if checked.Verified != verifiedFailed || checked.LastVerifiedAt != 0 {
		t.Errorf("a check of an offsite copy changed what the local archive's own check found: %q, last verified at %d", checked.Verified, checked.LastVerifiedAt)
	}
	if !passedOnRecord(adopted.copyOnRecord(t)) {
		t.Errorf("the copy that was read is not recorded as passed: %+v", adopted.copyOnRecord(t))
	}
}

func TestRetentionCountsAnAdoptedBackupAsReadOnceItsCopyPassed(t *testing.T) {
	adopted := newAdoptedBackup(t)
	proven := func() proofStrength {
		evidence, err := adopted.engine.recoveryEvidence(adoptedNodeID, adoptedTargetName)
		if err != nil {
			t.Fatal(err)
		}
		return provenStrengths(evidence)[adoptedBackupID]
	}
	if asAdopted := proven(); asAdopted != unproven {
		t.Fatalf("the fixture is void: an unchecked backup counts as proven (%d)", asAdopted)
	}

	adopted.passedItsCheck(t)

	if checked := proven(); checked != contentProven {
		t.Errorf("proof = %d, want %d: retention still treats a backup whose copy was read through as never read", checked, contentProven)
	}
}

func TestWhichCopysCheckIsTheBackupsVerdict(t *testing.T) {
	offsite := func(destID, status string) Location {
		return Location{Kind: "dest", DestID: destID, Name: destID, Type: "local", Status: status}
	}
	cases := []struct {
		name       string
		copies     []Location
		wantSource string
	}{
		{"a local archive alone", []Location{localCopy()}, sourceLocal},
		{"a local archive beside an offsite copy", []Location{localCopy(), offsite(adoptedDestID, "")}, sourceLocal},
		{"a row from before copies were recorded", storedLocations(""), sourceLocal},
		{"the one copy of an adopted backup", []Location{offsite(adoptedDestID, "")}, adoptedDestID},
		{"an adopted copy that lacks its envelope", []Location{offsite(adoptedDestID, LocationIncomplete)}, adoptedDestID},
		{"one copy and a destination that was never sent to", []Location{offsite(adoptedDestID, ""), offsite(secondDestID, "failed")}, adoptedDestID},
		{"one copy and a destination that is waiting for its window", []Location{offsite(secondDestID, "deferred"), offsite(adoptedDestID, "")}, adoptedDestID},
		{"two copies and no local archive", []Location{offsite(adoptedDestID, ""), offsite(secondDestID, "")}, ""},
		{"no copy that holds the archive", []Location{offsite(adoptedDestID, "failed")}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, source := range []string{sourceLocal, adoptedDestID, secondDestID} {
				if got, want := givesVerdict(c.copies, source), source == c.wantSource; got != want {
					t.Errorf("a check of %q gives the verdict: %v, want %v", source, got, want)
				}
			}
		})
	}
	if !givesVerdict([]Location{localCopy()}, "") {
		t.Error("an unnamed source is the local archive, and its check must give the verdict")
	}
}

func TestOnlyTheEnvelopeIsLeftOutOfWhetherAnArchiveVerifies(t *testing.T) {
	passed := func(name string) Check { return Check{Name: name, OK: true} }
	failed := func(name string) Check { return Check{Name: name, OK: false} }
	cases := []struct {
		name   string
		report VerificationReport
		want   bool
	}{
		{"every check passed", VerificationReport{OK: true, Checks: []Check{passed(checkCiphertextSHA), passed(checkArchiveComplete)}}, true},
		{"only the envelope is missing", VerificationReport{Checks: []Check{passed(checkCiphertextSHA), failed(replicaEnvelopeCheck), passed(checkArchiveComplete)}}, true},
		{"the archive does not hash to what was recorded", VerificationReport{Checks: []Check{failed(checkCiphertextSHA)}}, false},
		{"the archive could not be read", VerificationReport{Checks: []Check{failed(checkCiphertextReadable)}}, false},
		{"the envelope is missing and the archive is damaged", VerificationReport{Checks: []Check{passed(checkCiphertextSHA), failed(replicaEnvelopeCheck), failed(checkArchiveComplete)}}, false},
		{"a failed report that names no check", VerificationReport{}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.report.archiveVerifies(); got != c.want {
				t.Errorf("archiveVerifies = %v, want %v", got, c.want)
			}
		})
	}
}
