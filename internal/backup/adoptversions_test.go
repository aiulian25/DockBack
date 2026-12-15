package backup

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"dockback/internal/storage"
)

const (
	hiddenBackupID   = "bk-hidden"
	hiddenDestID     = "d-s3"
	hiddenPathPrefix = "tenant-a"
	s3AccessDenied   = "AccessDenied"
	s3NotImplemented = "NotImplemented"
)

var (
	wholeCopy     = []string{"", sidecarManifest, sidecarSignature}
	archiveAlone  = []string{""}
	wholeEnvelope = []string{sidecarManifest, sidecarSignature}
	signatureOnly = []string{sidecarSignature}
)

// orphanOnBucket writes one backup's archive and signed envelope to the bucket,
// with no catalog row, and returns the version the bucket gave the archive.
func orphanOnBucket(t *testing.T, e *Engine, bucket *versionedS3, backend storage.Backend) string {
	t.Helper()
	writeOrphan(t, e, backend, versionedArchiveKey, Manifest{
		BackupID: hiddenBackupID, NodeID: "node1", Stack: "web", TargetName: "nginx",
		CreatedAt: "2026-01-01T00:00:00Z", CipherSHA256: cipherDigest(t, orphanCiphertext),
	}, e.Key)
	stored := bucket.storedVersionIDs(versionedArchiveKey)
	if len(stored) == 0 {
		t.Fatal("the fixture's bucket did not keep the archive as a version")
	}
	return stored[len(stored)-1]
}

// deleteByKey deletes parts of the copy the way a delete by name does: on a
// bucket that keeps versions, each gets a delete marker and stays stored.
func deleteByKey(t *testing.T, backend storage.Backend, suffixes []string) {
	t.Helper()
	for _, suffix := range suffixes {
		if err := backend.Delete(context.Background(), versionedArchiveKey+suffix); err != nil {
			t.Fatal(err)
		}
	}
}

func adoptBucket(t *testing.T, e *Engine, backend storage.Backend) Adoption {
	t.Helper()
	adoption, err := e.AdoptFromBackend(context.Background(), backend, hiddenDestID, hiddenDestID, "s3")
	if err != nil {
		t.Fatal(err)
	}
	return adoption
}

// adoptedCopy is the bucket's copy as the catalog records it after an adoption.
func adoptedCopy(t *testing.T, e *Engine) Location {
	t.Helper()
	adopted, err := e.Store.GetBackup(hiddenBackupID)
	if err != nil {
		t.Fatalf("the catalog does not hold the backup: %v", err)
	}
	copies := e.locations(adopted)
	if len(copies) != 1 || copies[0].DestID != hiddenDestID {
		t.Fatalf("want the bucket's copy and no other, got %+v", copies)
	}
	return copies[0]
}

func readAdoptedArchive(t *testing.T, e *Engine) string {
	t.Helper()
	adopted, err := e.Store.GetBackup(hiddenBackupID)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := e.openVerified(context.Background(), adopted, hiddenDestID)
	if err != nil {
		t.Fatalf("the adopted copy cannot be read for a restore: %v", err)
	}
	defer archive.Close()
	body, err := io.ReadAll(archive)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// A bucket that keeps versions answers a delete by key with a delete marker and
// keeps the bytes. Whatever part of a copy is behind one, adoption finds the
// copy, records what it takes to read it, and a restore can read it.
func TestCopiesBehindDeleteMarkersAreAdopted(t *testing.T) {
	cases := []struct {
		name    string
		deleted []string
		status  string
	}{
		{"the whole copy was deleted", wholeCopy, LocationIncomplete},
		{"only the archive was deleted", archiveAlone, ""},
		{"only the envelope was deleted", wholeEnvelope, LocationIncomplete},
		{"only the signature was deleted", signatureOnly, LocationIncomplete},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, bucket, backend := versionedEngine(t, 0)
			archiveVersion := orphanOnBucket(t, e, bucket, backend)
			deleteByKey(t, backend, c.deleted)

			adoption := adoptBucket(t, e, backend)

			if adoption.Adopted != 1 || adoption.BehindDeleteMarkers != 1 || len(adoption.Skipped) != 0 || adoption.VersionsUnread != "" {
				t.Fatalf("want one backup adopted from behind a delete marker and nothing else said, got %+v", adoption)
			}
			found := adoptedCopy(t, e)
			if found.VersionID != archiveVersion {
				t.Errorf("the copy is recorded with version %q, want %q", found.VersionID, archiveVersion)
			}
			if found.Status != c.status {
				t.Errorf("the copy's status is %q (%s), want %q", found.Status, found.Detail, c.status)
			}
			if got := readAdoptedArchive(t, e); got != orphanCiphertext {
				t.Errorf("a restore would read %q, want the archive this backup wrote", got)
			}
		})
	}
}

// The copy adoption leaves incomplete is one a send can finish: it proves the
// archive behind the marker and writes the envelope where a read by key finds it.
func TestASendFinishesACopyAdoptedFromBehindDeleteMarkers(t *testing.T) {
	e, bucket, backend := versionedEngine(t, 0)
	archiveVersion := orphanOnBucket(t, e, bucket, backend)
	deleteByKey(t, backend, wholeCopy)
	adoptBucket(t, e, backend)
	fastMirrorRetries(t)

	if _, err := e.MirrorExisting(context.Background(), hiddenBackupID, []string{hiddenDestID}, true); err != nil {
		t.Fatalf("the send did not finish the copy: %v", err)
	}

	finished := adoptedCopy(t, e)
	if !finished.Healthy() || finished.VersionID != archiveVersion {
		t.Fatalf("want a finished copy still read as version %s, got %+v", archiveVersion, finished)
	}
	for _, suffix := range wholeEnvelope {
		envelopePart, err := backend.Get(context.Background(), versionedArchiveKey+suffix)
		if err != nil {
			t.Fatalf("%s is still not readable by key: %v", suffix, err)
		}
		envelopePart.Close()
	}
	if stored := bucket.storedVersionIDs(versionedArchiveKey); len(stored) != 1 {
		t.Errorf("the archive was sent again: the bucket stores versions %v", stored)
	}
}

// A backup DockBack deleted from such a bucket leaves its sidecars behind delete
// markers and no archive. That is not a backup to adopt or a skip to report.
func TestSidecarsADeleteLeftBehindAreNotReported(t *testing.T) {
	e, bucket, backend := versionedEngine(t, 0)
	archiveVersion := orphanOnBucket(t, e, bucket, backend)
	if err := backend.(storage.Versioned).DeleteVersion(context.Background(), versionedArchiveKey, archiveVersion); err != nil {
		t.Fatal(err)
	}
	deleteByKey(t, backend, wholeEnvelope)

	adoption := adoptBucket(t, e, backend)

	if adoption.Adopted != 0 || len(adoption.Skipped) != 0 {
		t.Fatalf("a deleted backup's sidecars are not a finding, got %+v", adoption)
	}
}

// A copy whose envelope was written again in the other form has its old one
// behind delete markers. The envelope readable by key speaks for the copy, and
// the old one is not read as a second backup.
func TestAnEnvelopeReadableByKeySpeaksForTheCopy(t *testing.T) {
	e, bucket, backend := versionedEngine(t, 0)
	ctx := context.Background()
	orphanOnBucket(t, e, bucket, backend)
	readable, err := backend.Get(ctx, versionedArchiveKey+sidecarManifest)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := readSidecar(readable, versionedArchiveKey+sidecarManifest)
	if err != nil {
		t.Fatal(err)
	}
	deleteByKey(t, backend, wholeEnvelope)
	if err := e.writeManifestSidecarSealed(ctx, backend, versionedArchiveKey, manifest, true); err != nil {
		t.Fatal(err)
	}

	adoption := adoptBucket(t, e, backend)

	if adoption.Adopted != 1 || adoption.BehindDeleteMarkers != 0 || len(adoption.Skipped) != 0 {
		t.Fatalf("want the copy adopted once, by the envelope readable by key, got %+v", adoption)
	}
	if found := adoptedCopy(t, e); !found.Healthy() {
		t.Fatalf("a copy with a whole envelope readable by key is a finished one, got %+v", found)
	}
}

// Behind a marker the key may hold more than one version. The one adopted is
// what the key answered with until it was deleted.
func TestTheVersionAdoptedIsTheOneTheKeyLastAnsweredWith(t *testing.T) {
	e, bucket, backend := versionedEngine(t, 0)
	if _, err := backend.Put(context.Background(), versionedArchiveKey, strings.NewReader("an earlier upload")); err != nil {
		t.Fatal(err)
	}
	lastUpload := orphanOnBucket(t, e, bucket, backend)
	deleteByKey(t, backend, wholeCopy)

	adoptBucket(t, e, backend)

	if found := adoptedCopy(t, e); found.VersionID != lastUpload {
		t.Fatalf("adopted version %q, want the last upload %q", found.VersionID, lastUpload)
	}
	if got := readAdoptedArchive(t, e); got != orphanCiphertext {
		t.Errorf("a restore would read %q, want the last upload", got)
	}
}

// A second scan of the same bucket takes nothing up twice.
func TestACopyBehindDeleteMarkersIsAdoptedOnce(t *testing.T) {
	e, bucket, backend := versionedEngine(t, 0)
	orphanOnBucket(t, e, bucket, backend)
	deleteByKey(t, backend, wholeCopy)
	adoptBucket(t, e, backend)

	again := adoptBucket(t, e, backend)

	if again.Adopted != 0 || len(again.Skipped) != 1 || again.Skipped[0].Reason != SkipCatalogued {
		t.Fatalf("want nothing adopted and the copy reported as catalogued, got %+v", again)
	}
}

// When the bucket refuses the version listing, adoption still takes up what a
// read by key finds, and says that it could not look behind delete markers.
func TestAdoptionSaysWhenItCouldNotLookBehindDeleteMarkers(t *testing.T) {
	e, bucket, backend := versionedEngine(t, 0)
	orphanOnBucket(t, e, bucket, backend)
	bucket.refuseVersionListings(http.StatusForbidden, s3AccessDenied)

	adoption := adoptBucket(t, e, backend)

	if adoption.Adopted != 1 || adoption.BehindDeleteMarkers != 0 {
		t.Fatalf("the copy readable by key must still be adopted, got %+v", adoption)
	}
	if !strings.Contains(adoption.VersionsUnread, s3AccessDenied) {
		t.Fatalf("want the refusal reported, got %q", adoption.VersionsUnread)
	}
	if found := adoptedCopy(t, e); found.VersionID != "" || !found.Healthy() {
		t.Fatalf("a copy whose version could not be listed is a finished one read by key, got %+v", found)
	}
	if got := readAdoptedArchive(t, e); got != orphanCiphertext {
		t.Errorf("a restore would read %q, want the archive this backup wrote", got)
	}
}

// A provider with no version listing keeps no versions, so there is nothing it
// failed to show.
func TestAProviderWithoutVersionsLeavesNothingUnread(t *testing.T) {
	e, bucket, backend := versionedEngine(t, 0)
	orphanOnBucket(t, e, bucket, backend)
	bucket.refuseVersionListings(http.StatusNotImplemented, s3NotImplemented)

	adoption := adoptBucket(t, e, backend)

	if adoption.Adopted != 1 || adoption.VersionsUnread != "" {
		t.Fatalf("want the copy adopted and nothing said about versions, got %+v", adoption)
	}
}

// orphanUnderPathPrefix writes one backup with no catalog row through a
// destination configured under a path prefix. It returns that destination and
// the version the bucket gave the archive.
func orphanUnderPathPrefix(t *testing.T, e *Engine, bucket *versionedS3) (prefixed storage.Backend, archiveVersion string) {
	t.Helper()
	endpoint, err := url.Parse(bucket.URL)
	if err != nil {
		t.Fatal(err)
	}
	prefixed, err = storage.NewFromConfig("s3", map[string]string{"endpoint": endpoint.Host, "bucket": versionedBucket, "access_key": "test", "secret_key": "test-secret", "insecure": "true", "region": "us-east-1", "path": hiddenPathPrefix})
	if err != nil {
		t.Fatal(err)
	}
	writeOrphan(t, e, prefixed, versionedArchiveKey, Manifest{BackupID: hiddenBackupID, NodeID: "node1", TargetName: "nginx", CreatedAt: "2026-01-01T00:00:00Z"}, e.Key)
	stored := bucket.storedVersionIDs(hiddenPathPrefix + "/" + versionedArchiveKey)
	if len(stored) != 1 {
		t.Fatalf("the fixture's bucket stores %v for the archive under the prefix", stored)
	}
	return prefixed, stored[0]
}

// A destination configured under a path prefix lists its versions under the
// keys its reads take, or nothing behind a marker would ever match.
func TestCopiesBehindDeleteMarkersAreFoundUnderAPathPrefix(t *testing.T) {
	e, bucket, _ := versionedEngine(t, 0)
	prefixed, archiveVersion := orphanUnderPathPrefix(t, e, bucket)
	deleteByKey(t, prefixed, wholeCopy)

	adoption := adoptBucket(t, e, prefixed)

	if adoption.Adopted != 1 || adoption.BehindDeleteMarkers != 1 {
		t.Fatalf("want the copy under the prefix adopted from behind its marker, got %+v", adoption)
	}
	if found := adoptedCopy(t, e); found.VersionID != archiveVersion {
		t.Fatalf("recorded version %q, and the bucket stores %q under the prefix", found.VersionID, archiveVersion)
	}
}

// What is behind a marker is decided by what the listing says of each entry,
// not by the order the entries arrive in.
func TestWhatIsBehindAMarkerDoesNotDependOnListingOrder(t *testing.T) {
	written := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	later := func(hours int) time.Time { return written.Add(time.Duration(hours) * time.Hour) }
	listing := []storage.ObjectVersion{
		{Key: "deleted", VersionID: "first", ModifiedAt: later(0)},
		{Key: "deleted", VersionID: "second", ModifiedAt: later(1)},
		{Key: "deleted", VersionID: "marker", DeleteMarker: true, Current: true, ModifiedAt: later(2)},
		{Key: "current", VersionID: "only", Current: true, ModifiedAt: later(0)},
		{Key: "marker-alone", VersionID: "marker", DeleteMarker: true, Current: true, ModifiedAt: later(0)},
		{Key: "written-again", VersionID: "old-marker", DeleteMarker: true, ModifiedAt: later(1)},
		{Key: "written-again", VersionID: "again", Current: true, ModifiedAt: later(2)},
	}

	hidden := hiddenBehindMarkers(listing)

	if len(hidden) != 1 || hidden["deleted"].VersionID != "second" {
		t.Fatalf("want only the deleted key, at its last upload, got %+v", hidden)
	}
}

// A copy that is still the newest object at its key is recorded with the
// version the bucket holds it under, the way an upload records its own.
func TestACopyListedByKeyIsAdoptedWithItsVersion(t *testing.T) {
	e, bucket, backend := versionedEngine(t, 0)
	archiveVersion := orphanOnBucket(t, e, bucket, backend)

	adoption := adoptBucket(t, e, backend)

	if adoption.Adopted != 1 || adoption.BehindDeleteMarkers != 0 || len(adoption.Skipped) != 0 || adoption.VersionsUnread != "" {
		t.Fatalf("want one backup adopted and nothing else said, got %+v", adoption)
	}
	found := adoptedCopy(t, e)
	if found.VersionID != archiveVersion || found.Unversioned || !found.Healthy() {
		t.Fatalf("want a finished copy recorded as version %s, got %+v", archiveVersion, found)
	}
	if got := readAdoptedArchive(t, e); got != orphanCiphertext {
		t.Errorf("a restore would read %q, want the archive this backup wrote", got)
	}
}

// A newer object written at the key after the adoption does not stand in for
// the backup: a restore still reads the bytes that were adopted.
func TestAnAdoptedCopyIsNotReplacedByANewerObjectAtItsKey(t *testing.T) {
	e, bucket, backend := versionedEngine(t, 0)
	orphanOnBucket(t, e, bucket, backend)
	adoptBucket(t, e, backend)
	if _, err := backend.Put(context.Background(), versionedArchiveKey, strings.NewReader("someone-else")); err != nil {
		t.Fatal(err)
	}

	if got := readAdoptedArchive(t, e); got != orphanCiphertext {
		t.Errorf("a restore would read %q, want the archive this backup wrote", got)
	}
}

// Deleting an adopted backup removes the version it was adopted as. The bucket
// stops storing the archive, so a later scan has nothing to bring back.
func TestADeletedAdoptedBackupDoesNotComeBack(t *testing.T) {
	e, bucket, backend := versionedEngine(t, 0)
	orphanOnBucket(t, e, bucket, backend)
	adoptBucket(t, e, backend)
	adopted, err := e.Store.GetBackup(hiddenBackupID)
	if err != nil {
		t.Fatal(err)
	}

	deletion, err := e.DeleteBackup(context.Background(), adopted)

	if err != nil || !deletion.Removed || !Reclaimed(deletion.Copies) {
		t.Fatalf("want the backup deleted and its bytes freed, got %+v, %v", deletion, err)
	}
	if stored := bucket.storedVersionIDs(versionedArchiveKey); len(stored) != 0 {
		t.Fatalf("the bucket still stores the archive as %v", stored)
	}
	if again := adoptBucket(t, e, backend); again.Adopted != 0 || len(again.Skipped) != 0 {
		t.Fatalf("a deleted backup came back, or what it left was reported: %+v", again)
	}
}

// A key may hold more than one version. The one recorded is the one a read by
// key answers with, which is the archive the adoption found.
func TestTheVersionAdoptedIsTheOneTheKeyAnswersWith(t *testing.T) {
	e, bucket, backend := versionedEngine(t, 0)
	if _, err := backend.Put(context.Background(), versionedArchiveKey, strings.NewReader("an earlier upload")); err != nil {
		t.Fatal(err)
	}
	lastUpload := orphanOnBucket(t, e, bucket, backend)

	adoptBucket(t, e, backend)

	if found := adoptedCopy(t, e); found.VersionID != lastUpload {
		t.Fatalf("adopted version %q, want the last upload %q", found.VersionID, lastUpload)
	}
}

// S3 lists an object written before the bucket kept versions under the null
// version id, which names whatever the key holds outside versioning and not
// these bytes. Such a copy is adopted as it was written: read by key.
func TestACopyStoredOutsideVersioningIsAdoptedByKey(t *testing.T) {
	e, bucket, backend := versionedEngine(t, 0)
	orphanOnBucket(t, e, bucket, backend)
	bucket.storedBeforeVersioning(t, versionedArchiveKey)

	adoption := adoptBucket(t, e, backend)

	if adoption.Adopted != 1 || adoption.VersionsUnread != "" {
		t.Fatalf("want the copy adopted and nothing said about versions, got %+v", adoption)
	}
	if found := adoptedCopy(t, e); found.VersionID != "" || !found.Healthy() {
		t.Fatalf("want a finished copy with no version on record, got %+v", found)
	}
	if got := readAdoptedArchive(t, e); got != orphanCiphertext {
		t.Errorf("a restore would read %q, want the archive this backup wrote", got)
	}
}

// The keys of a path prefix are matched the same for a copy read by key.
func TestACopyUnderAPathPrefixIsAdoptedWithItsVersion(t *testing.T) {
	e, bucket, _ := versionedEngine(t, 0)
	prefixed, archiveVersion := orphanUnderPathPrefix(t, e, bucket)

	adoptBucket(t, e, prefixed)

	if found := adoptedCopy(t, e); found.VersionID != archiveVersion {
		t.Fatalf("recorded version %q, and the bucket stores %q under the prefix", found.VersionID, archiveVersion)
	}
}

// Only an archive its key still answers with, under an id that names its
// bytes, has a version to record from the listing.
func TestOnlyAnArchiveItsKeyAnswersWithHasAVersionToRecord(t *testing.T) {
	listing := []storage.ObjectVersion{
		{Key: "listed.dback", VersionID: "earlier"},
		{Key: "listed.dback", VersionID: "newest", Current: true},
		{Key: "deleted.dback", VersionID: "behind-the-marker"},
		{Key: "deleted.dback", VersionID: "marker", DeleteMarker: true, Current: true},
		{Key: "outside-versioning.dback", VersionID: storage.NullVersionID, Current: true},
		{Key: "no-id.dback", Current: true},
		{Key: "listed.dback" + sidecarManifest, VersionID: "of-the-sidecar", Current: true},
	}

	versions := currentArchiveVersions(listing)

	if len(versions) != 1 || versions["listed.dback"] != "newest" {
		t.Fatalf("want only the listed archive, at its newest version, got %+v", versions)
	}
}

// adoptedRetentionDays is how long the fixture's bucket retains what it is sent.
const adoptedRetentionDays = 30

// Under Object Lock the bucket refuses to remove a version while its retention
// runs, and adoption reads no retention from the bucket. So the delete of an
// adopted copy is asked for, refused, and reported as a copy still stored: the
// backup stays in the catalog with its envelope, to be tried again.
func TestAnAdoptedCopyUnderRetentionIsNotCalledDeleted(t *testing.T) {
	e, bucket, backend := versionedEngine(t, adoptedRetentionDays)
	orphanOnBucket(t, e, bucket, backend)
	adoptBucket(t, e, backend)
	adopted, err := e.Store.GetBackup(hiddenBackupID)
	if err != nil {
		t.Fatal(err)
	}

	deletion, err := e.DeleteBackup(context.Background(), adopted)

	kept := deletion.Kept()
	if err != nil || deletion.Removed || len(kept) != 1 || kept[0].Outcome != CopyFailed {
		t.Fatalf("want the retained copy reported as still stored, got %+v, %v", deletion, err)
	}
	if stored := bucket.storedVersionIDs(versionedArchiveKey); len(stored) != 1 {
		t.Fatalf("the bucket stores %v for the retained archive", stored)
	}
	for _, suffix := range wholeEnvelope {
		envelopePart, err := backend.Get(context.Background(), versionedArchiveKey+suffix)
		if err != nil {
			t.Fatalf("%s of a copy that stays is no longer readable by key: %v", suffix, err)
		}
		envelopePart.Close()
	}
}
