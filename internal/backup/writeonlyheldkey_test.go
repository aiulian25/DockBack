package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"dockback/internal/crypto"
	"dockback/internal/notify"
	"dockback/internal/storage"
	"dockback/internal/store"
)

// A restore that was given an offline key holds it engine-wide until it ends, and
// work that has nothing to do with that restore sees it: a scrub, a drill, the
// first verification of a backup made meanwhile. A key of another keypair cannot
// open a backup, and treating it as "the key is here" recorded a sound write-only
// backup as failed and raised a bit-rot alert for it. These tests hold such a key
// to what it is for that work: no key at all.

const (
	sealedBackupID   = "sealed"
	sealedTargetName = "app"
	sealedNodeName   = "node1"
	sealedStorageKey = sealedNodeName + "/" + sealedTargetName + "/" + sealedBackupID + ".dback"
	notAnOfflineKey  = "not a key"
)

// sealedFixture is one write-only backup with a real archive in local storage, the
// key of the keypair it was sealed to, and the key of a keypair it was not.
type sealedFixture struct {
	engine   *Engine
	manifest *Manifest
	// ownKey opens the backup. foreignKey is a sound key of another keypair.
	ownKey, foreignKey string
	ciphertext         []byte
	notified           []string
}

func newSealedFixture(t *testing.T) *sealedFixture {
	t.Helper()
	backend, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { catalog.Close() })

	fixture := &sealedFixture{}
	fixture.engine = &Engine{
		Store: catalog, Storage: backend, Key: bytes.Repeat([]byte{0x2b}, 32),
		Log:    func(string, string, string) {},
		Notify: func(kind, _, _ string) { fixture.notified = append(fixture.notified, kind) },
	}

	publicKey, ownKey, err := crypto.NewBackupKeypair()
	if err != nil {
		t.Fatal(err)
	}
	_, foreignKey, err := crypto.NewBackupKeypair()
	if err != nil {
		t.Fatal(err)
	}
	fixture.ownKey, fixture.foreignKey = ownKey, foreignKey

	dataKey, err := crypto.NewDataKey()
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := crypto.WrapKeyPub(dataKey, publicKey)
	if err != nil {
		t.Fatal(err)
	}
	fixture.manifest = &Manifest{
		Version: ManifestVersion, BackupID: sealedBackupID, TargetName: sealedTargetName,
		Format:        Format{Encryption: "AES-256-GCM (DBACKv1 chunked)", Archive: "tar"},
		Volumes:       []VolumeRef{{Destination: "/data"}},
		WrappedKeyPub: wrapped, BackupPubFP: crypto.BackupPubFP(publicKey),
	}
	fixture.ciphertext = sealedArchive(t, dataKey)
	fixture.store(t, sealedBackupID)
	return fixture
}

// archiveContents is what a test archive holds as its one member, and how it is
// compressed ("" is zstd, as a run writes it by default).
type archiveContents struct {
	algorithm string
	member    []byte
}

var smallestArchive = archiveContents{member: []byte(`{"version":1}`)}

// sealedArchive is a whole archive as a run writes one: tar, zstd, AES-256-GCM.
func sealedArchive(t *testing.T, dataKey []byte) []byte {
	t.Helper()
	return sealedArchiveHolding(t, dataKey, smallestArchive)
}

// sealedArchiveHolding is such an archive with the contents the caller names.
func sealedArchiveHolding(t *testing.T, dataKey []byte, contents archiveContents) []byte {
	t.Helper()
	var plain bytes.Buffer
	compressed, err := newCompressWriter(&plain, contents.algorithm, zstd.SpeedDefault, 0)
	if err != nil {
		t.Fatal(err)
	}
	archive := tar.NewWriter(compressed)
	member := contents.member
	header := &tar.Header{Name: "manifest.json", Mode: 0o600, Size: int64(len(member)), Typeflag: tar.TypeReg}
	if err := archive.WriteHeader(header); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write(member); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	var ciphertext bytes.Buffer
	if _, err := crypto.Encrypt(&ciphertext, bytes.NewReader(plain.Bytes()), dataKey); err != nil {
		t.Fatal(err)
	}
	return ciphertext.Bytes()
}

// store puts the archive in storage and records a finished backup of it, sealed as
// the fixture's manifest says.
func (f *sealedFixture) store(t *testing.T, id string) *store.Backup {
	t.Helper()
	if _, err := f.engine.Storage.Put(context.Background(), sealedStorageKey, bytes.NewReader(f.ciphertext)); err != nil {
		t.Fatal(err)
	}
	cipherSHA, err := crypto.CipherSHA256(bytes.NewReader(f.ciphertext))
	if err != nil {
		t.Fatal(err)
	}
	row := &store.Backup{
		ID: id, NodeID: sealedNodeName, TargetName: sealedTargetName, Status: "success",
		StorageKey: sealedStorageKey, CipherSHA256: cipherSHA, ManifestJSON: mustJSON(f.manifest),
		LocationsJSON: mustJSON([]Location{localCopy()}),
	}
	storeBackup(t, f.engine, row)
	return row
}

// whileARestoreHolds puts key where a restore that was given it keeps it.
func (f *sealedFixture) whileARestoreHolds(key string) {
	f.engine.restorePriv.Store(&key)
}

func (f *sealedFixture) catalogRow(t *testing.T, id string) *store.Backup {
	t.Helper()
	row, err := f.engine.Store.GetBackup(id)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func (f *sealedFixture) scrub(t *testing.T) *VerificationReport {
	t.Helper()
	return f.engine.Scrub(context.Background(), f.catalogRow(t, sealedBackupID), sourceLocal)
}

func (f *sealedFixture) wasNotified(kind string) bool {
	for _, sent := range f.notified {
		if sent == kind {
			return true
		}
	}
	return false
}

// outcomeOf is how one named check went: "passed", "failed", or "" when it did not run.
func outcomeOf(report *VerificationReport, name string) string {
	for _, check := range report.Checks {
		if check.Name != name {
			continue
		}
		if check.OK {
			return "passed"
		}
		return "failed"
	}
	return ""
}

func TestAScrubIgnoresAnOfflineKeyOfAnotherKeypair(t *testing.T) {
	fixture := newSealedFixture(t)
	fixture.whileARestoreHolds(fixture.foreignKey)

	report := fixture.scrub(t)

	if !report.OK {
		t.Fatalf("a sound write-only backup failed its scrub because a restore held another keypair's key: %s", report.Summary())
	}
	if got := outcomeOf(report, checkArchivePayload); got != "passed" {
		t.Errorf("%s = %q, want passed: the backup is checked from its stored bytes, as with no key", checkArchivePayload, got)
	}
	if got := outcomeOf(report, checkArchiveKey); got != "" {
		t.Errorf("%s = %q, want it not run: that key was never this backup's to try", checkArchiveKey, got)
	}
	if report.readTheContents() {
		t.Error("the report says the contents were read, with no key that opens them")
	}
	if got := fixture.catalogRow(t, sealedBackupID).Verified; got != verifiedOK {
		t.Errorf("catalog says %q, want %q", got, verifiedOK)
	}
	if fixture.wasNotified(notify.KindScrubFailed) {
		t.Error("a scrub-failed alert was sent for a backup nothing is wrong with")
	}
}

func TestAFirstVerificationIgnoresAnOfflineKeyOfAnotherKeypair(t *testing.T) {
	const madeMeanwhile = "made-meanwhile"
	fixture := newSealedFixture(t)
	// A backup made while the restore runs: a scheduled run, or the restore's own
	// safety snapshot, sealed to today's keypair and not the restored backup's.
	made := fixture.store(t, madeMeanwhile)
	fixture.whileARestoreHolds(fixture.foreignKey)

	fixture.engine.verifyCapture(context.Background(), made, fixture.manifest, sealedTargetName, sealedNodeName)

	if got := fixture.catalogRow(t, madeMeanwhile).Verified; got != verifiedOK {
		t.Errorf("catalog says %q, want %q", got, verifiedOK)
	}
	if fixture.wasNotified(notify.KindVerifyFailed) {
		t.Error("a verification-failed alert was sent for a backup nothing is wrong with")
	}
	if !fixture.wasNotified(notify.KindBackupSuccess) {
		t.Error("the backup was not reported as verified")
	}
}

func TestAScrubStillReadsABackupWhoseOwnKeyIsHeld(t *testing.T) {
	fixture := newSealedFixture(t)
	fixture.whileARestoreHolds(fixture.ownKey)

	report := fixture.scrub(t)

	if !report.OK || !report.readTheContents() {
		t.Fatalf("with its own key held the backup must be read through: %s", report.Summary())
	}
	if got := outcomeOf(report, checkArchivePayload); got != "" {
		t.Errorf("%s = %q, want it not run: the contents were read", checkArchivePayload, got)
	}
}

func TestAScrubWithNoKeyHeldChecksTheStoredBytes(t *testing.T) {
	fixture := newSealedFixture(t)

	report := fixture.scrub(t)

	if !report.OK || outcomeOf(report, checkArchivePayload) != "passed" || report.readTheContents() {
		t.Fatalf("with no key the backup is verified from its stored bytes and not read: %s", report.Summary())
	}
}

// The right keypair's key that still cannot unwrap the data key is a finding about
// the backup. Ignoring a foreign key must not turn it into a pass.
func TestAScrubWithTheRightKeyStillFailsABackupItCannotOpen(t *testing.T) {
	fixture := newSealedFixture(t)
	damaged := *fixture.manifest
	damaged.WrappedKeyPub = strings.Repeat("A", len(damaged.WrappedKeyPub))
	row := fixture.catalogRow(t, sealedBackupID)
	row.ManifestJSON = mustJSON(damaged)
	if err := fixture.engine.Store.UpdateBackup(row); err != nil {
		t.Fatal(err)
	}
	fixture.whileARestoreHolds(fixture.ownKey)

	report := fixture.scrub(t)

	if report.OK || outcomeOf(report, checkArchiveKey) != "failed" {
		t.Fatalf("a data key that its own keypair cannot unwrap must fail %s: %s", checkArchiveKey, report.Summary())
	}
	if !fixture.wasNotified(notify.KindScrubFailed) {
		t.Error("no scrub-failed alert for a backup that cannot be opened")
	}
}

func TestADrillOfASealedBackupIsSkippedUnlessItsOwnKeyIsHeld(t *testing.T) {
	fixture := newSealedFixture(t)
	row := fixture.catalogRow(t, sealedBackupID)

	held := []struct {
		name      string
		key       string
		drillable bool
	}{
		{"no key", "", false},
		{"another keypair's key", fixture.foreignKey, false},
		{"something that is not a key", notAnOfflineKey, false},
		{"its own key", fixture.ownKey, true},
	}
	for _, situation := range held {
		t.Run(situation.name, func(t *testing.T) {
			fixture.engine.restorePriv.Store(nil)
			if situation.key != "" {
				fixture.whileARestoreHolds(situation.key)
			}
			reason := fixture.engine.DrillSkipReason(row)
			if situation.drillable && reason != "" {
				t.Fatalf("a drill must be possible, got skip reason %q", reason)
			}
			if !situation.drillable && !strings.Contains(reason, "write-only") {
				t.Fatalf("the drill must be skipped as write-only, got %q", reason)
			}
		})
	}
}

// A manifest with no recorded fingerprint cannot be compared by keypair, so the
// wrap itself has to say whether the held key is this backup's.
func TestAHeldKeyIsMatchedByTheWrapWhenNoFingerprintWasRecorded(t *testing.T) {
	fixture := newSealedFixture(t)
	unlabelled := *fixture.manifest
	unlabelled.BackupPubFP = ""
	row := fixture.catalogRow(t, sealedBackupID)
	row.ManifestJSON = mustJSON(unlabelled)
	if err := fixture.engine.Store.UpdateBackup(row); err != nil {
		t.Fatal(err)
	}

	fixture.whileARestoreHolds(fixture.foreignKey)
	if report := fixture.scrub(t); !report.OK || outcomeOf(report, checkArchivePayload) != "passed" {
		t.Fatalf("another keypair's key must be ignored here too: %s", report.Summary())
	}

	fixture.whileARestoreHolds(fixture.ownKey)
	if report := fixture.scrub(t); !report.OK || !report.readTheContents() {
		t.Fatalf("its own key must still read it through: %s", report.Summary())
	}
}
