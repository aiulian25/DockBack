package backup

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dockback/internal/crypto"
	"dockback/internal/storage"
	"dockback/internal/store"
)

const replicaWrappedKey = "wrapped-key-of-this-backup"

func replicaManifest(t *testing.T) []byte {
	t.Helper()
	manBytes, err := json.Marshal(Manifest{BackupID: "bk-replica", NodeID: "node1", TargetName: "nginx", CreatedAt: "2026-01-01T00:00:00Z", WrappedKey: replicaWrappedKey})
	if err != nil {
		t.Fatal(err)
	}
	return manBytes
}

// blockSidecar makes the destination refuse one object by holding a directory at its
// path, and returns how to stop refusing.
func blockSidecar(t *testing.T, dir, suffix string) func() {
	t.Helper()
	blocker := filepath.Join(dir, lockArchiveKey+suffix)
	if err := os.MkdirAll(blocker, 0o755); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.RemoveAll(blocker); err != nil {
			t.Fatal(err)
		}
	}
}

// fastMirrorRetries keeps a refusal that reads as transient from taking 20 seconds.
func fastMirrorRetries(t *testing.T) {
	t.Helper()
	original := mirrorRetryBackoff
	mirrorRetryBackoff = time.Millisecond
	t.Cleanup(func() { mirrorRetryBackoff = original })
}

func onlyDest(t *testing.T, locs []Location) Location {
	t.Helper()
	if len(locs) != 1 || locs[0].Kind != "dest" {
		t.Fatalf("want one destination copy, got %+v", locs)
	}
	return locs[0]
}

func storedBackup(t *testing.T, e *Engine, st *store.Store, manBytes []byte, locs []Location) *store.Backup {
	t.Helper()
	if err := st.UpsertNode(&store.Node{ID: "node1", Name: "node1", Transport: "local", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	b := &store.Backup{ID: "bk-replica", NodeID: "node1", TargetName: "nginx", Status: "success", StorageKey: lockArchiveKey,
		ManifestJSON: string(manBytes), LocationsJSON: mustJSON(locs)}
	if err := st.CreateBackup(b); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// Each required object failing alone leaves a copy that is on record as not
// protection, and repairing it writes the envelope and never resends the archive.
func TestAnEnvelopeThatFailsLeavesARepairableCopy(t *testing.T) {
	cases := []struct {
		name, blocked string
		seal          string
		wantObjects   []string
	}{
		{"readable manifest", sidecarManifest, "false", []string{sidecarManifest, sidecarSignature}},
		{"signature", sidecarSignature, "false", []string{sidecarManifest, sidecarSignature}},
		{"sealed manifest", sidecarSealed, "true", []string{sidecarSealed}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, st, key, _ := lockTestEngine(t)
			ctx := context.Background()
			if _, err := e.Storage.Put(ctx, lockArchiveKey, strings.NewReader("ciphertext-bytes")); err != nil {
				t.Fatal(err)
			}
			manBytes := replicaManifest(t)
			dir := t.TempDir()
			sealDest(t, st, key, "d1", dir, c.seal)
			fastMirrorRetries(t)
			unblock := blockSidecar(t, dir, c.blocked)

			copyLocation := onlyDest(t, e.mirror(ctx, "bk-replica", lockArchiveKey, manBytes, nil, false, true, repairPlan{}))
			if copyLocation.Status != LocationIncomplete || !strings.Contains(copyLocation.Detail, "envelope") {
				t.Fatalf("archive without its envelope must be incomplete, got %+v", copyLocation)
			}
			if noData(copyLocation.Status) || !needsPublishing(copyLocation.Status) {
				t.Fatal("an incomplete copy holds data, so restore and prune must see it, and it still needs publishing")
			}
			if d, _ := st.GetDestination("d1"); d.Status != "error" {
				t.Fatalf("the destination must read as failing, got %q", d.Status)
			}

			// A marker in place of the archive shows a repair did not send it again.
			const remote = "the bytes already on the destination"
			archive := filepath.Join(dir, lockArchiveKey)
			if err := os.WriteFile(archive, []byte(remote), 0o640); err != nil {
				t.Fatal(err)
			}
			unblock()
			storedBackup(t, e, st, manBytes, []Location{{Kind: "local", Name: "local", Type: "local"}, copyLocation})
			if _, err := e.MirrorExisting(ctx, "bk-replica", nil, true); err != nil {
				t.Fatal(err)
			}

			got, err := st.GetBackup("bk-replica")
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range e.locations(got) {
				if l.Kind == "dest" && (l.Status != "" || l.Detail != "") {
					t.Fatalf("a repaired copy is an ordinary good copy, got %+v", l)
				}
			}
			if body, _ := os.ReadFile(archive); string(body) != remote {
				t.Fatalf("the repair sent the archive again: %q", body)
			}
			for _, suffix := range c.wantObjects {
				if _, err := os.Stat(filepath.Join(dir, lockArchiveKey+suffix)); err != nil {
					t.Errorf("%s missing after the repair: %v", suffix, err)
				}
			}
			if _, err := e.MirrorExisting(ctx, "bk-replica", nil, true); err == nil {
				t.Fatal("once repaired, there must be nothing left to mirror")
			}
		})
	}
}

// The test that matters: with the catalog gone, only the destination's own objects
// are left. They cannot be taken up before the repair and can after it.
func TestOnlyACompleteReplicaSurvivesLosingTheCatalog(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	if _, err := e.Storage.Put(ctx, lockArchiveKey, strings.NewReader("ciphertext-bytes")); err != nil {
		t.Fatal(err)
	}
	manBytes := replicaManifest(t)
	dir := t.TempDir()
	sealDest(t, st, key, "d1", dir, "false")
	fastMirrorRetries(t)
	unblock := blockSidecar(t, dir, sidecarManifest)
	be, err := storage.NewLocalFromConfig(map[string]string{"path": dir})
	if err != nil {
		t.Fatal(err)
	}
	cleanInstance := func() *Engine {
		clean, _, _, _ := lockTestEngine(t)
		clean.Key = key
		return clean
	}

	onlyDest(t, e.mirror(ctx, "bk-replica", lockArchiveKey, manBytes, nil, false, true, repairPlan{}))
	if adoption, err := cleanInstance().AdoptFromBackend(ctx, be, "d1", "d1", "local"); err != nil || adoption.Adopted != 0 {
		t.Fatalf("a copy without its envelope cannot be taken up: adopted %d, %v", adoption.Adopted, err)
	}

	unblock()
	repaired := onlyDest(t, e.mirror(ctx, "bk-replica", lockArchiveKey, manBytes, nil, false, true, repairPlan{holding: map[string]Location{"d1": {DestID: "d1"}}}))
	if repaired.Status != "" {
		t.Fatalf("repair failed: %+v", repaired)
	}
	if adoption, err := cleanInstance().AdoptFromBackend(ctx, be, "d1", "d1", "local"); err != nil || adoption.Adopted != 1 {
		t.Fatalf("a repaired copy must stand alone: adopted %d, %v", adoption.Adopted, err)
	}
}

// droppingBackend reports success for sidecar writes and stores nothing.
type droppingBackend struct{ storage.Backend }

func (d droppingBackend) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	return 0, nil
}

func TestPublishEnvelopeDoesNotTakeAWriteOnTrust(t *testing.T) {
	e, _, _, _ := lockTestEngine(t)
	ctx := context.Background()
	if err := e.publishEnvelope(ctx, droppingBackend{e.Storage}, lockArchiveKey, replicaManifest(t), false); err == nil {
		t.Fatal("a write that did not land must not count")
	}
}

// A file lock waits for the whole publication, so the envelope can still be finished.
func TestAFilesystemLockWaitsForTheWholePublication(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	if _, err := e.Storage.Put(ctx, lockArchiveKey, strings.NewReader("ciphertext-bytes")); err != nil {
		t.Fatal(err)
	}
	manBytes := replicaManifest(t)
	dir := t.TempDir()
	lockDest(t, st, key, "d1", dir, 30)
	fastMirrorRetries(t)
	unblock := blockSidecar(t, dir, sidecarSignature)

	copyLocation := onlyDest(t, e.mirror(ctx, "bk-replica", lockArchiveKey, manBytes, nil, false, true, repairPlan{}))
	if copyLocation.Status != LocationIncomplete || copyLocation.Immutable {
		t.Fatalf("nothing is locked yet, so nothing may claim to be: %+v", copyLocation)
	}
	assertWritable(t, filepath.Join(dir, lockArchiveKey), true)

	unblock()
	repaired := onlyDest(t, e.mirror(ctx, "bk-replica", lockArchiveKey, manBytes, nil, false, true, repairPlan{holding: map[string]Location{"d1": copyLocation}}))
	if repaired.Status != "" || !repaired.Immutable {
		t.Fatalf("a finished copy takes its lock: %+v", repaired)
	}
	for _, name := range []string{lockArchiveKey, lockArchiveKey + sidecarManifest, lockArchiveKey + sidecarSignature} {
		assertWritable(t, filepath.Join(dir, name), false)
	}
}

// A copy found by a scrub may already be locked. Its archive stays as it is and keeps
// the expiry it has, because the lock did not restart.
func TestRepairOfALockedArchiveLeavesItAlone(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	manBytes := replicaManifest(t)
	dir := t.TempDir()
	lockDest(t, st, key, "d1", dir, 30)
	archive := filepath.Join(dir, lockArchiveKey)
	if err := os.MkdirAll(filepath.Dir(archive), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, []byte("locked bytes"), 0o440); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Storage.Put(ctx, lockArchiveKey, strings.NewReader("different local bytes")); err != nil {
		t.Fatal(err)
	}
	lockedUntil := time.Now().Add(10 * 24 * time.Hour).Unix()
	prior := Location{DestID: "d1", Status: LocationIncomplete, Immutable: true, LockUntil: lockedUntil}

	repaired := onlyDest(t, e.mirror(ctx, "bk-replica", lockArchiveKey, manBytes, nil, false, true, repairPlan{holding: map[string]Location{"d1": prior}}))
	if repaired.Status != "" || !repaired.Immutable || repaired.LockUntil != lockedUntil {
		t.Fatalf("repair must keep the archive's lock: %+v", repaired)
	}
	if body, _ := os.ReadFile(archive); string(body) != "locked bytes" {
		t.Fatalf("a locked archive was overwritten: %q", body)
	}
	assertWritable(t, filepath.Join(dir, lockArchiveKey+sidecarManifest), false)
}

func TestARepairFindingNoArchiveUploadsItAgain(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	if _, err := e.Storage.Put(ctx, lockArchiveKey, strings.NewReader("ciphertext-bytes")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	sealDest(t, st, key, "d1", dir, "false")
	repaired := onlyDest(t, e.mirror(ctx, "bk-replica", lockArchiveKey, replicaManifest(t), nil, false, true, repairPlan{holding: map[string]Location{"d1": {DestID: "d1", Status: LocationIncomplete}}}))
	if repaired.Status != "" {
		t.Fatalf("repair failed: %+v", repaired)
	}
	if body, _ := os.ReadFile(filepath.Join(dir, lockArchiveKey)); string(body) != "ciphertext-bytes" {
		t.Fatalf("the archive was not uploaded: %q", body)
	}
}

// A scrub catches what an older version recorded as good: this is how existing rows
// get found, and the status it leaves is the one a repair acts on.
func TestScrubFindsAnUnusableEnvelopeOnAReplica(t *testing.T) {
	stale, _ := json.Marshal(Manifest{BackupID: "bk-replica", WrappedKey: "a key from before a rotation"})
	cases := []struct {
		name           string
		manifest       func(t *testing.T) []byte
		sidecar        []byte
		wantProblem    string
		wantIncomplete bool
	}{
		{name: "missing", manifest: replicaManifest, wantProblem: "missing", wantIncomplete: true},
		{name: "another wrapped key", manifest: replicaManifest, sidecar: stale, wantProblem: "wrapped key", wantIncomplete: true},
		{name: "matching", manifest: replicaManifest, sidecar: replicaManifest(t)},
		{name: "legacy archive needs none", manifest: func(t *testing.T) []byte {
			legacy, _ := json.Marshal(Manifest{BackupID: "bk-replica"})
			return legacy
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, st, key, _ := lockTestEngine(t)
			ctx := context.Background()
			dir := t.TempDir()
			sealDest(t, st, key, "d1", dir, "false")
			be, err := storage.NewLocalFromConfig(map[string]string{"path": dir})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := be.Put(ctx, lockArchiveKey, strings.NewReader("not a real archive")); err != nil {
				t.Fatal(err)
			}
			if c.sidecar != nil {
				if err := e.writeManifestSidecarSealed(ctx, be, lockArchiveKey, c.sidecar, false); err != nil {
					t.Fatal(err)
				}
			}
			b := storedBackup(t, e, st, c.manifest(t), []Location{{Kind: "local", Name: "local", Type: "local"}, {Kind: "dest", DestID: "d1", Name: "d1", Type: "local"}})

			rep := e.Scrub(ctx, b, "d1")
			var problem string
			for _, check := range rep.Checks {
				if check.Name == replicaEnvelopeCheck && !check.OK {
					problem = check.Info
				}
			}
			if c.wantProblem == "" && problem != "" {
				t.Fatalf("no problem expected, got %q", problem)
			}
			if !strings.Contains(problem, c.wantProblem) {
				t.Fatalf("problem = %q, want it to mention %q", problem, c.wantProblem)
			}
			if l := recordedReplica(t, e, st); (l.Status == LocationIncomplete) != c.wantIncomplete {
				t.Fatalf("status = %q, want incomplete: %v", l.Status, c.wantIncomplete)
			}
		})
	}
}

func TestLocalScrubDoesNotAskForAReplicaEnvelope(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	ctx := context.Background()
	if _, err := e.Storage.Put(ctx, lockArchiveKey, strings.NewReader("not a real archive")); err != nil {
		t.Fatal(err)
	}
	b := storedBackup(t, e, st, replicaManifest(t), []Location{{Kind: "local", Name: "local", Type: "local"}})
	for _, check := range e.Scrub(ctx, b, "local").Checks {
		if check.Name == replicaEnvelopeCheck {
			t.Fatalf("this check is about replicas: %+v", check)
		}
	}
}

func assertWritable(t *testing.T, path string, want bool) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm()&0o200 != 0; got != want {
		t.Errorf("%s writable = %v, want %v", filepath.Base(path), got, want)
	}
}

// DBC-002. A scrub reads an archive for up to an hour holding the row it loaded
// first, and an upload holds one for as long as it sends. Each of the tests below
// hands such a worker the row as it stood before somebody else saved, which is what
// finishing late means.

const (
	replicaBackupID     = "bk-replica"
	replicaDestID       = "d1"
	replicaRewrappedKey = "wrapped-again-by-a-key-rotation"
)

func catalogRow(t *testing.T, st *store.Store) *store.Backup {
	t.Helper()
	b, err := st.GetBackup(replicaBackupID)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func recordedLocalCopy(t *testing.T, e *Engine, st *store.Store) Location {
	t.Helper()
	b := catalogRow(t, st)
	for _, loc := range e.locations(b) {
		if loc.Kind == "local" {
			return loc
		}
	}
	t.Fatalf("no local copy among %s", b.LocationsJSON)
	return Location{}
}

func recordedReplica(t *testing.T, e *Engine, st *store.Store) Location {
	t.Helper()
	return copyOn(t, e, st, replicaBackupID, replicaDestID)
}

func replicaCopy(status string) Location {
	return Location{Kind: "dest", DestID: replicaDestID, Name: replicaDestID, Type: "local", Status: status}
}

// replicaFixture stores a backup whose local archive is there and whose
// destination exists, with the copies given.
func replicaFixture(t *testing.T, copies ...Location) (*Engine, *store.Store) {
	t.Helper()
	return replicaFixtureIn(t, t.TempDir(), copies...)
}

// replicaFixtureIn is replicaFixture with the destination's folder given.
func replicaFixtureIn(t *testing.T, destinationDir string, copies ...Location) (*Engine, *store.Store) {
	t.Helper()
	e, st, key, _ := lockTestEngine(t)
	if _, err := e.Storage.Put(context.Background(), lockArchiveKey, strings.NewReader("ciphertext-bytes")); err != nil {
		t.Fatal(err)
	}
	sealDest(t, st, key, replicaDestID, destinationDir, "false")
	storedBackup(t, e, st, replicaManifest(t), copies)
	return e, st
}

func TestAScrubThatEndsLateKeepsWhatWasSavedWhileItRead(t *testing.T) {
	e, st := replicaFixture(t, localCopy(), replicaCopy("failed"))
	ctx := context.Background()
	heldByTheScrub := catalogRow(t, st)

	if _, err := e.MirrorExisting(ctx, replicaBackupID, nil, true); err != nil {
		t.Fatal(err)
	}
	rewrapped, _ := json.Marshal(Manifest{BackupID: replicaBackupID, WrappedKey: replicaRewrappedKey})
	if err := st.UpdateBackupManifest(replicaBackupID, string(rewrapped)); err != nil {
		t.Fatal(err)
	}

	e.Scrub(ctx, heldByTheScrub, "local")

	saved := catalogRow(t, st)
	if sent := recordedReplica(t, e, st); sent.Status != "" {
		t.Errorf("the scrub took back a copy that was sent while it read: %+v", sent)
	}
	if saved.ManifestJSON != string(rewrapped) {
		t.Errorf("the scrub put back the key the rotation replaced: %s", saved.ManifestJSON)
	}
	if read := recordedLocalCopy(t, e, st); read.VerifiedAt == 0 || read.VerifyOK == nil {
		t.Errorf("the scrub's own result was not recorded: %+v", read)
	}
	if saved.Verified != verifiedFailed {
		t.Errorf("verified = %q, want the scrub's verdict on an archive that does not read", saved.Verified)
	}
}

func TestACopyCheckThatEndsLateKeepsAFailedVerdict(t *testing.T) {
	e, st := replicaFixture(t, localCopy(), replicaCopy(""))
	ctx := context.Background()
	seeded := catalogRow(t, st)
	seeded.Verified = verifiedOK
	if err := st.UpdateBackup(seeded); err != nil {
		t.Fatal(err)
	}
	heldByTheCopyCheck := catalogRow(t, st)

	e.Scrub(ctx, catalogRow(t, st), "local")
	if failed := catalogRow(t, st); failed.Verified != verifiedFailed {
		t.Fatalf("verified = %q, want the local scrub to have failed it", failed.Verified)
	}

	e.Scrub(ctx, heldByTheCopyCheck, replicaDestID)

	saved := catalogRow(t, st)
	if saved.Verified != verifiedFailed {
		t.Errorf("verified = %q: checking another copy brought a failed backup back to verified", saved.Verified)
	}
	if read := recordedLocalCopy(t, e, st); read.VerifyOK == nil || *read.VerifyOK {
		t.Errorf("the local copy's failed check was lost: %+v", read)
	}
	if checked := recordedReplica(t, e, st); checked.VerifiedAt == 0 {
		t.Errorf("the copy check's own result was not recorded: %+v", checked)
	}
}

func TestAScrubOfACopyThatWasWrittenAgainSaysNothingAboutTheNewOne(t *testing.T) {
	firstVersion := replicaCopy("")
	firstVersion.VersionID = "version-1"
	e, st := replicaFixture(t, localCopy(), firstVersion)
	heldByTheScrub := catalogRow(t, st)

	secondVersion := firstVersion
	secondVersion.VersionID = "version-2"
	rewritten := catalogRow(t, st)
	rewritten.LocationsJSON = mustJSON([]Location{localCopy(), secondVersion})
	if err := st.UpdateBackup(rewritten); err != nil {
		t.Fatal(err)
	}

	e.Scrub(context.Background(), heldByTheScrub, replicaDestID)

	current := recordedReplica(t, e, st)
	if current.VersionID != "version-2" {
		t.Errorf("version = %q: the scrub put back the version it read", current.VersionID)
	}
	if current.VerifiedAt != 0 || current.VerifyOK != nil {
		t.Errorf("a result about version-1 was recorded against version-2: %+v", current)
	}
}

func TestAScrubOfABackupThatMovedSaysNothingAboutItsNewPlace(t *testing.T) {
	e, st := replicaFixture(t, localCopy())
	ctx := context.Background()
	var alerts []string
	e.Notify = func(_, title, _ string) { alerts = append(alerts, title) }
	seeded := catalogRow(t, st)
	seeded.Verified = verifiedOK
	if err := st.UpdateBackup(seeded); err != nil {
		t.Fatal(err)
	}
	heldByTheScrub := catalogRow(t, st)

	const movedKey = "node1/web/moved/2026-01-01_00-00-00_abc.dback"
	if err := st.SetBackupStorageKey(replicaBackupID, movedKey); err != nil {
		t.Fatal(err)
	}
	if err := e.Storage.Delete(ctx, lockArchiveKey); err != nil {
		t.Fatal(err)
	}

	e.Scrub(ctx, heldByTheScrub, "local")

	saved := catalogRow(t, st)
	if saved.StorageKey != movedKey {
		t.Errorf("storage key = %q: the scrub pointed the backup back at the place it left", saved.StorageKey)
	}
	if saved.Verified != verifiedOK {
		t.Errorf("verified = %q: reading the old place failed the backup in its new one", saved.Verified)
	}
	if len(alerts) != 0 {
		t.Errorf("alerted about bytes that are no longer this backup's: %v", alerts)
	}
}

// A share or a folder gives a second upload no version to tell it from the first,
// so the count of what was sent to the copy is all that can.
func TestAScrubOfAnUnversionedCopyThatWasSentAgainSaysNothingAboutTheNewOne(t *testing.T) {
	destinationDir := t.TempDir()
	e, st := replicaFixtureIn(t, destinationDir, localCopy(), replicaCopy(LocationIncomplete))
	// The archive is gone from a folder that still holds another backup. Nothing
	// is sent into one that holds nothing at all (emptyfolder.go).
	holdAnotherBackup(t, destinationDir)
	ctx := context.Background()
	heldByTheScrub := catalogRow(t, st)

	if _, err := e.MirrorExisting(ctx, replicaBackupID, nil, true); err != nil {
		t.Fatal(err)
	}
	resent := recordedReplica(t, e, st)
	if resent.Status != "" || resent.VersionID != "" || resent.Generation != 1 {
		t.Fatalf("want a good copy with no version and one more send on its count, got %+v", resent)
	}

	e.Scrub(ctx, heldByTheScrub, replicaDestID)

	if current := recordedReplica(t, e, st); current != resent {
		t.Errorf("a result about the copy before it was sent again changed the new one:\n got %+v\nwant %+v", current, resent)
	}
}

func TestOnlyWhatReachedACopyCountsAsAnotherSend(t *testing.T) {
	const sendsBefore = 2
	cases := []struct {
		name, status string
		want         int
	}{
		{"the archive and its envelope", "", sendsBefore + 1},
		{"the archive without its envelope", LocationIncomplete, sendsBefore + 1},
		{"a failed attempt", "failed", sendsBefore},
		{"a deferred attempt", "deferred", sendsBefore},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			prior := replicaCopy("failed")
			prior.Generation = sendsBefore
			merged := mergeLocations([]Location{localCopy(), prior}, []Location{replicaCopy(c.status)})
			if got := onlyDest(t, merged[1:]).Generation; got != c.want {
				t.Errorf("generation = %d, want %d", got, c.want)
			}
		})
	}
	firstEntry := mergeLocations([]Location{localCopy()}, []Location{replicaCopy("")})
	if got := onlyDest(t, firstEntry[1:]).Generation; got != 0 {
		t.Errorf("a copy's first entry starts the count, got %d", got)
	}
}

func TestAnUploadUnderAKeyTheBackupHasLeftIsNotRecordedAsACopy(t *testing.T) {
	e, st := replicaFixture(t, localCopy(), replicaCopy("deferred"))
	heldByTheUpload := catalogRow(t, st)
	if err := st.SetBackupStorageKey(replicaBackupID, "node1/web/moved/2026-01-01_00-00-00_abc.dback"); err != nil {
		t.Fatal(err)
	}

	_, err := e.recordMirror(heldByTheUpload, []Location{replicaCopy("")}, true, time.Now())

	if !errors.Is(err, errCopyReplaced) {
		t.Fatalf("err = %v, want the upload refused as being about another key", err)
	}
	if pending := recordedReplica(t, e, st); pending.Status != "deferred" {
		t.Errorf("the copy must stay to be sent under the new key, got %+v", pending)
	}
}

type firstVerification struct {
	engine *Engine
	store  *store.Store
	alerts []string
	errors []string
}

func newFirstVerification(t *testing.T, copies ...Location) *firstVerification {
	t.Helper()
	run := &firstVerification{}
	run.engine, run.store = replicaFixture(t, copies...)
	run.engine.Notify = func(_, title, _ string) { run.alerts = append(run.alerts, title) }
	run.engine.Log = func(_, level, message string) {
		if level == "ERR" {
			run.errors = append(run.errors, message)
		}
	}
	return run
}

func (run *firstVerification) conclude(heldByTheRun *store.Backup, passed bool) {
	report := &VerificationReport{OK: passed}
	run.engine.concludeFirstVerification(heldByTheRun, copyRead(heldByTheRun, sourceLocal), report, "nginx", "node1")
}

// A run holds its row from storing the archive until it has read it back, which
// for a large archive is long enough for the offsite drain and a key rotation.
func TestTheFirstVerificationKeepsWhatWasSavedWhileItRead(t *testing.T) {
	run := newFirstVerification(t, localCopy(), replicaCopy("deferred"))
	heldByTheRun := catalogRow(t, run.store)
	if _, err := run.engine.MirrorExisting(context.Background(), replicaBackupID, nil, true); err != nil {
		t.Fatal(err)
	}
	rewrapped, _ := json.Marshal(Manifest{BackupID: replicaBackupID, WrappedKey: replicaRewrappedKey})
	if err := run.store.UpdateBackupManifest(replicaBackupID, string(rewrapped)); err != nil {
		t.Fatal(err)
	}

	run.conclude(heldByTheRun, true)

	saved := catalogRow(t, run.store)
	if saved.Verified != verifiedOK || saved.LastVerifiedAt == 0 {
		t.Errorf("verified = %q at %d, want the verdict saved and the scrub clock seeded", saved.Verified, saved.LastVerifiedAt)
	}
	if sent := recordedReplica(t, run.engine, run.store); sent.Status != "" {
		t.Errorf("the run took back a copy that was sent while it verified: %+v", sent)
	}
	manifest := &Manifest{}
	if err := unmarshal(saved.ManifestJSON, manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.WrappedKey != replicaRewrappedKey {
		t.Errorf("wrapped key = %q: the run put back the key the rotation replaced", manifest.WrappedKey)
	}
	if manifest.Verification == nil || !manifest.Verification.OK {
		t.Errorf("the stored manifest must carry the report, got %+v", manifest.Verification)
	}
	if len(run.alerts) != 1 || !strings.Contains(run.alerts[0], "Backup verified") {
		t.Errorf("alerts = %v, want the one saying it verified", run.alerts)
	}
}

func TestAVerdictTheCatalogDoesNotHoldIsNotAnnouncedAsVerified(t *testing.T) {
	run := newFirstVerification(t, localCopy())
	heldByTheRun := catalogRow(t, run.store)
	if err := run.store.DeleteBackup(replicaBackupID); err != nil {
		t.Fatal(err)
	}

	run.conclude(heldByTheRun, true)

	if len(run.alerts) != 0 {
		t.Errorf("announced a verdict that was never saved: %v", run.alerts)
	}
	if len(run.errors) != 1 || !strings.Contains(run.errors[0], "could not be saved") {
		t.Errorf("errors = %v, want the one saying the result could not be saved", run.errors)
	}
	if heldByTheRun.Verified == verifiedOK {
		t.Error("the run's own row reads as verified, so its retention sweep would prune on a verdict nobody holds")
	}
}

func TestAFailedFirstVerificationIsAnnouncedEvenUnsaved(t *testing.T) {
	run := newFirstVerification(t, localCopy())
	heldByTheRun := catalogRow(t, run.store)
	if err := run.store.DeleteBackup(replicaBackupID); err != nil {
		t.Fatal(err)
	}

	run.conclude(heldByTheRun, false)

	if len(run.alerts) != 1 || !strings.Contains(run.alerts[0], "VERIFICATION FAILED") {
		t.Errorf("alerts = %v, want the warning not to trust this backup", run.alerts)
	}
}

// DBC-004. The local archive can be lost while a destination still holds the same
// bytes without their envelope. Each test below starts there: only the fixture's
// local archive is removed, and the catalog and the destination stay as they were.

const (
	lostSourceCiphertext = "ciphertext-bytes"
	secondReplicaDestID  = "d2"
)

type incompleteReplica struct {
	engine  *Engine
	store   *store.Store
	destDir string
	alerts  []string
}

func cipherDigest(t *testing.T, body string) string {
	t.Helper()
	digest, err := crypto.CipherSHA256(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

// anIncompleteReplica mirrors with one sidecar refused, so the archive reaches the
// destination without its envelope, then lets the destination accept again.
func anIncompleteReplica(t *testing.T) *incompleteReplica {
	t.Helper()
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	if _, err := e.Storage.Put(ctx, lockArchiveKey, strings.NewReader(lostSourceCiphertext)); err != nil {
		t.Fatal(err)
	}
	manBytes := replicaManifest(t)
	replica := &incompleteReplica{engine: e, store: st, destDir: t.TempDir()}
	e.Notify = func(_, title, _ string) { replica.alerts = append(replica.alerts, title) }
	sealDest(t, st, key, replicaDestID, replica.destDir, "false")
	fastMirrorRetries(t)
	unblock := blockSidecar(t, replica.destDir, sidecarManifest)
	incomplete := onlyDest(t, e.mirror(ctx, replicaBackupID, lockArchiveKey, manBytes, nil, false, true, repairPlan{}))
	if incomplete.Status != LocationIncomplete {
		t.Fatalf("the fixture needs an archive without its envelope, got %+v", incomplete)
	}
	unblock()
	b := storedBackup(t, e, st, manBytes, []Location{localCopy(), incomplete})
	b.CipherSHA256 = cipherDigest(t, lostSourceCiphertext)
	if err := st.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}
	return replica
}

// loseSourceOfAnIncompleteReplica is anIncompleteReplica with only the local
// archive removed.
func loseSourceOfAnIncompleteReplica(t *testing.T) *incompleteReplica {
	t.Helper()
	lost := anIncompleteReplica(t)
	if err := lost.engine.Storage.Delete(context.Background(), lockArchiveKey); err != nil {
		t.Fatal(err)
	}
	return lost
}

func (l *incompleteReplica) remoteArchive() string { return filepath.Join(l.destDir, lockArchiveKey) }

// addSecondDestination gives the backup another destination whose copy never got
// the archive, and returns where that destination keeps its objects.
func (l *incompleteReplica) addSecondDestination(t *testing.T, status string) string {
	t.Helper()
	dir := t.TempDir()
	sealDest(t, l.store, l.engine.Key, secondReplicaDestID, dir, "false")
	neverSent := Location{Kind: "dest", DestID: secondReplicaDestID, Name: secondReplicaDestID, Type: "local", Status: status}
	err := l.store.ReviseBackupLocations(replicaBackupID, func(current store.BackupCopies) (string, error) {
		return mustJSON(append(storedLocations(current.LocationsJSON), neverSent)), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// failVerification leaves the verdict a local scrub that no longer verifies does.
func (l *incompleteReplica) failVerification(t *testing.T) {
	t.Helper()
	b := catalogRow(t, l.store)
	b.Verified = verifiedFailed
	if err := l.store.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}
}

func (l *incompleteReplica) adoptedByACleanCatalog(t *testing.T) int {
	t.Helper()
	clean, _, _, _ := lockTestEngine(t)
	clean.Key = l.engine.Key
	be, err := storage.NewLocalFromConfig(map[string]string{"path": l.destDir})
	if err != nil {
		t.Fatal(err)
	}
	adoption, err := clean.AdoptFromBackend(context.Background(), be, replicaDestID, replicaDestID, "local")
	if err != nil {
		t.Fatal(err)
	}
	return adoption.Adopted
}

func (l *incompleteReplica) assertNoEnvelopeWasPublished(t *testing.T) {
	t.Helper()
	for _, suffix := range requiredSidecarSuffixes(false) {
		if onDisk(l.destDir, lockArchiveKey+suffix) {
			t.Errorf("%s was published for an archive nobody could vouch for", suffix)
		}
	}
}

// The finding: the archive is on the destination and only its envelope is missing,
// and the envelope is built from the catalog, not from the archive that was lost.
func TestAnIncompleteReplicaIsFinishedAfterItsSourceIsLost(t *testing.T) {
	lost := loseSourceOfAnIncompleteReplica(t)
	e, st := lost.engine, lost.store
	ctx := context.Background()
	if adopted := lost.adoptedByACleanCatalog(t); adopted != 0 {
		t.Fatalf("before the repair the destination cannot stand alone, yet %d were taken up", adopted)
	}

	if _, err := e.MirrorExisting(ctx, replicaBackupID, nil, true); err != nil {
		t.Fatalf("the envelope needs nothing from the archive that was lost: %v", err)
	}

	if repaired := recordedReplica(t, e, st); repaired.Status != "" || repaired.GaveUp || repaired.Detail != "" {
		t.Fatalf("an intact archive with its envelope is an ordinary good copy, got %+v", repaired)
	}
	if body, _ := os.ReadFile(lost.remoteArchive()); string(body) != lostSourceCiphertext {
		t.Fatalf("the destination's archive was changed: %q", body)
	}
	if _, present, err := e.Storage.Stat(ctx, lockArchiveKey); err != nil || present {
		t.Fatalf("the repair must not need a local archive: present %v, %v", present, err)
	}
	if adopted := lost.adoptedByACleanCatalog(t); adopted != 1 {
		t.Fatalf("a clean catalog must be able to take up the repaired point, adopted %d", adopted)
	}
}

func TestTheDrainFinishesAnIncompleteReplicaWithoutItsSource(t *testing.T) {
	lost := loseSourceOfAnIncompleteReplica(t)
	e, st := lost.engine, lost.store

	if ran := e.DrainOffsite(context.Background(), time.Now()); ran != 1 {
		t.Fatalf("the incomplete copy is due: ran %d", ran)
	}

	if repaired := recordedReplica(t, e, st); repaired.Status != "" || repaired.GaveUp {
		t.Fatalf("the drain gave up on bytes that were there all along: %+v", repaired)
	}
	if len(lost.alerts) != 0 {
		t.Fatalf("nothing went wrong, so nobody is told: %v", lost.alerts)
	}
}

// A wrong remote digest: an envelope would vouch for bytes that are not this
// backup's, with nothing left to replace them from.
func TestADamagedReplicaIsNotVouchedForWithoutItsSource(t *testing.T) {
	lost := loseSourceOfAnIncompleteReplica(t)
	e, st := lost.engine, lost.store
	ctx := context.Background()
	if err := os.WriteFile(lost.remoteArchive(), []byte("other bytes under the same name"), 0o640); err != nil {
		t.Fatal(err)
	}

	if _, err := e.MirrorExisting(ctx, replicaBackupID, nil, true); err != nil {
		t.Fatalf("a damaged copy is an outcome to record, not an error: %v", err)
	}

	damaged := recordedReplica(t, e, st)
	if damaged.Status != LocationIncomplete || !damaged.GaveUp || !strings.Contains(damaged.Detail, "does not match") {
		t.Fatalf("the copy must hold its bytes on record and say they are not this backup's: %+v", damaged)
	}
	lost.assertNoEnvelopeWasPublished(t)
	if adopted := lost.adoptedByACleanCatalog(t); adopted != 0 {
		t.Fatalf("a damaged archive was made adoptable: %d", adopted)
	}
	if len(lost.alerts) != 1 {
		t.Fatalf("losing the last sound copy is said once: %v", lost.alerts)
	}
	if ran := e.DrainOffsite(ctx, time.Now().Add(offsiteRetryMax)); ran != 0 {
		t.Fatalf("it must not keep reading a copy that cannot be repaired: ran %d", ran)
	}
}

func TestAReplicaWhoseArchiveIsGoneTooIsGivenUp(t *testing.T) {
	lost := loseSourceOfAnIncompleteReplica(t)
	e, st := lost.engine, lost.store
	ctx := context.Background()
	if err := os.Remove(lost.remoteArchive()); err != nil {
		t.Fatal(err)
	}

	if ran := e.DrainOffsite(ctx, time.Now()); ran != 1 {
		t.Fatalf("the incomplete copy is due: ran %d", ran)
	}

	gone := recordedReplica(t, e, st)
	if gone.Status != "failed" || !gone.GaveUp || !strings.Contains(gone.Detail, "local archive") {
		t.Fatalf("with no bytes anywhere the copy holds nothing and says why: %+v", gone)
	}
	lost.assertNoEnvelopeWasPublished(t)
	if len(lost.alerts) != 1 {
		t.Fatalf("a copy that cannot be made is said once: %v", lost.alerts)
	}
}

// A destination that answers and cannot be read has not been shown to be damaged,
// so the copy keeps its place and is tried again.
func TestAReplicaThatCannotBeReadIsTriedAgain(t *testing.T) {
	lost := loseSourceOfAnIncompleteReplica(t)
	e, st := lost.engine, lost.store
	ctx := context.Background()
	if err := os.Remove(lost.remoteArchive()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lost.remoteArchive(), 0o750); err != nil {
		t.Fatal(err)
	}

	if ran := e.DrainOffsite(ctx, time.Now()); ran != 1 {
		t.Fatalf("the incomplete copy is due: ran %d", ran)
	}

	unread := recordedReplica(t, e, st)
	if unread.Status != LocationIncomplete || unread.GaveUp || unread.Attempts != 1 || unread.NextAttemptAt == 0 {
		t.Fatalf("an unread archive is one failed attempt, not a verdict: %+v", unread)
	}
	lost.assertNoEnvelopeWasPublished(t)

	if err := os.Remove(lost.remoteArchive()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lost.remoteArchive(), []byte(lostSourceCiphertext), 0o640); err != nil {
		t.Fatal(err)
	}
	e.DrainOffsite(ctx, time.Unix(unread.NextAttemptAt, 0))
	if repaired := recordedReplica(t, e, st); repaired.Status != "" || repaired.GaveUp {
		t.Fatalf("once it reads, the copy is finished: %+v", repaired)
	}
}

// Each destination is planned on its own: one that already holds the archive is
// finished, and one that needs the archive is the only one that cannot be.
func TestOnlyACopyThatNeedsTheArchiveWaitsForIt(t *testing.T) {
	lost := loseSourceOfAnIncompleteReplica(t)
	e, st := lost.engine, lost.store
	ctx := context.Background()
	lost.addSecondDestination(t, "failed")

	if _, err := e.MirrorExisting(ctx, replicaBackupID, nil, true); err != nil {
		t.Fatalf("one destination that cannot be sent to must not stop another being finished: %v", err)
	}
	if repaired := recordedReplica(t, e, st); repaired.Status != "" {
		t.Fatalf("the copy that held its archive must be finished: %+v", repaired)
	}
	if waiting := copyOn(t, e, st, replicaBackupID, secondReplicaDestID); waiting.Status != "failed" {
		t.Fatalf("a copy that never got the archive cannot have become one: %+v", waiting)
	}

	e.DrainOffsite(ctx, time.Now())
	abandoned := copyOn(t, e, st, replicaBackupID, secondReplicaDestID)
	if !abandoned.GaveUp || !strings.Contains(abandoned.Detail, "local archive") {
		t.Fatalf("the copy that needs the archive must say why it stopped: %+v", abandoned)
	}
	if repaired := recordedReplica(t, e, st); repaired.Status != "" || repaired.GaveUp {
		t.Fatalf("giving up on one destination touched another: %+v", repaired)
	}
}

// A local scrub can notice the loss before the drain's next attempt, and a source
// that failed verification is not sent anywhere. Finishing a copy sends nothing
// from that source, so the verdict must not leave the copy unfinished.
func TestAScrubThatNoticesTheLossFirstDoesNotStopTheRepair(t *testing.T) {
	lost := loseSourceOfAnIncompleteReplica(t)
	e, st := lost.engine, lost.store
	ctx := context.Background()
	e.Scrub(ctx, catalogRow(t, st), sourceLocal)
	if scrubbed := catalogRow(t, st); scrubbed.Verified != verifiedFailed {
		t.Fatalf("the fixture needs the local scrub to have failed, verified = %q", scrubbed.Verified)
	}
	lost.alerts = nil

	if ran := e.DrainOffsite(ctx, time.Now()); ran != 1 {
		t.Fatalf("an envelope sends nothing from the source that failed: ran %d", ran)
	}

	if repaired := recordedReplica(t, e, st); repaired.Status != "" || repaired.GaveUp {
		t.Fatalf("the copy was left unfinished: %+v", repaired)
	}
	if adopted := lost.adoptedByACleanCatalog(t); adopted != 1 {
		t.Fatalf("a clean catalog must be able to take up the repaired point, adopted %d", adopted)
	}
	if len(lost.alerts) != 0 {
		t.Fatalf("nothing went wrong with the copy, so nobody is told: %v", lost.alerts)
	}
}

// The gate still does what it is for: with the local archive there and failed, a
// destination that needs it is sent nothing, while the copy that already holds its
// archive is finished from the destination's own bytes.
func TestAFailedSourceIsStillSentNowhereWhileACopyIsFinished(t *testing.T) {
	replica := anIncompleteReplica(t)
	e, st := replica.engine, replica.store
	secondDir := replica.addSecondDestination(t, "deferred")
	replica.failVerification(t)

	if ran := e.DrainOffsite(context.Background(), time.Now()); ran != 1 {
		t.Fatalf("only the copy that needs nothing from the source is due: ran %d", ran)
	}

	if repaired := recordedReplica(t, e, st); repaired.Status != "" || repaired.GaveUp {
		t.Fatalf("the copy that held its archive must be finished: %+v", repaired)
	}
	if waiting := copyOn(t, e, st, replicaBackupID, secondReplicaDestID); waiting.Status != "deferred" || waiting.GaveUp {
		t.Fatalf("a source that failed verification changed a copy that needs it: %+v", waiting)
	}
	if onDisk(secondDir, lockArchiveKey) {
		t.Fatal("a source that failed verification was sent to a destination")
	}
}

// A source that failed verification cannot vouch for a copy any more than a missing
// one can, so the destination's archive is read back, and nothing is sent from the
// source to replace bytes that do not match.
func TestACopyIsNotVouchedForByASourceThatFailedVerification(t *testing.T) {
	const otherBytes = "other bytes under the same name"
	replica := anIncompleteReplica(t)
	e, st := replica.engine, replica.store
	if err := os.WriteFile(replica.remoteArchive(), []byte(otherBytes), 0o640); err != nil {
		t.Fatal(err)
	}
	replica.failVerification(t)

	if ran := e.DrainOffsite(context.Background(), time.Now()); ran != 1 {
		t.Fatalf("the incomplete copy is due: ran %d", ran)
	}

	damaged := recordedReplica(t, e, st)
	if damaged.Status != LocationIncomplete || !damaged.GaveUp || !strings.Contains(damaged.Detail, "does not match") {
		t.Fatalf("the copy must say its bytes are not this backup's: %+v", damaged)
	}
	replica.assertNoEnvelopeWasPublished(t)
	if body, _ := os.ReadFile(replica.remoteArchive()); string(body) != otherBytes {
		t.Fatalf("the source that failed verification was sent over the copy: %q", body)
	}
	if len(replica.alerts) != 1 {
		t.Fatalf("a copy that cannot be finished is said once: %v", replica.alerts)
	}
}

const recordedVersion = "version-this-backup-wrote"

func lockedIncompleteCopy(lockedUntil int64) Location {
	return Location{Kind: "dest", DestID: replicaDestID, Name: replicaDestID, Type: "local", Status: LocationIncomplete,
		VersionID: recordedVersion, Immutable: true, LockUntil: lockedUntil}
}

// A send that reaches nothing has changed nothing on the destination, so the copy is
// still the archive it was, under the version and the lock it had. Recorded as
// failed or deferred it would read as holding no bytes: a later send would upload
// again, or with the local archive gone, give the copy up.
func TestASendThatDeliversNothingKeepsWhatTheCopyHolds(t *testing.T) {
	start, end := closedWindow()
	cases := []struct {
		name        string
		destination func(t *testing.T, st *store.Store, key []byte)
	}{
		{"outside its upload window", func(t *testing.T, st *store.Store, key []byte) {
			windowDest(t, st, key, replicaDestID, t.TempDir(), start, end)
		}},
		{"settings that cannot be read", func(t *testing.T, st *store.Store, _ []byte) {
			unreadable := &store.Destination{ID: replicaDestID, Name: replicaDestID, Type: "local", Enabled: true, ConfigEnc: []byte("sealed under another key")}
			if err := st.CreateDestination(unreadable); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, st, key, _ := lockTestEngine(t)
			ctx := context.Background()
			if _, err := e.Storage.Put(ctx, lockArchiveKey, strings.NewReader(lostSourceCiphertext)); err != nil {
				t.Fatal(err)
			}
			c.destination(t, st, key)
			lockedUntil := time.Now().Add(10 * 24 * time.Hour).Unix()
			held := repairPlan{holding: map[string]Location{replicaDestID: lockedIncompleteCopy(lockedUntil)}}

			kept := onlyDest(t, e.mirror(ctx, replicaBackupID, lockArchiveKey, replicaManifest(t), nil, false, false, held))

			if kept.Status != LocationIncomplete || kept.Detail == "" {
				t.Fatalf("the copy still holds its archive, and must say why it was not finished: %+v", kept)
			}
			if kept.VersionID != recordedVersion || !kept.Immutable || kept.LockUntil != lockedUntil {
				t.Fatalf("the version and the lock the archive has were dropped: %+v", kept)
			}
		})
	}
}

// A locked archive whose envelope fails a second time is still locked.
func TestARepairThatFailsAgainKeepsTheArchivesLock(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	ctx := context.Background()
	dir := t.TempDir()
	lockDest(t, st, key, replicaDestID, dir, 30)
	archive := filepath.Join(dir, lockArchiveKey)
	if err := os.MkdirAll(filepath.Dir(archive), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, []byte("locked bytes"), 0o440); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Storage.Put(ctx, lockArchiveKey, strings.NewReader(lostSourceCiphertext)); err != nil {
		t.Fatal(err)
	}
	fastMirrorRetries(t)
	blockSidecar(t, dir, sidecarSignature)
	lockedUntil := time.Now().Add(10 * 24 * time.Hour).Unix()
	held := repairPlan{holding: map[string]Location{replicaDestID: {DestID: replicaDestID, Status: LocationIncomplete, Immutable: true, LockUntil: lockedUntil}}}

	again := onlyDest(t, e.mirror(ctx, replicaBackupID, lockArchiveKey, replicaManifest(t), nil, false, true, held))

	if again.Status != LocationIncomplete {
		t.Fatalf("the envelope is still refused, so the copy is still incomplete: %+v", again)
	}
	if !again.Immutable || again.LockUntil != lockedUntil {
		t.Fatalf("prune would be told this archive is free to delete: %+v", again)
	}
}

// versionedShelf is a destination that keeps what each upload wrote under its own
// version id, the way a bucket with versioning does: the key answers for whatever
// is current, and a version id for the bytes one upload wrote.
type versionedShelf struct {
	storage.Backend
	versions map[string]string
}

func (s versionedShelf) PutVersion(ctx context.Context, key string, r io.Reader) (int64, string, error) {
	size, err := s.Backend.Put(ctx, key, r)
	return size, "", err
}

func (s versionedShelf) GetVersion(_ context.Context, _, versionID string) (io.ReadCloser, error) {
	body, kept := s.versions[versionID]
	if !kept {
		return nil, errors.New("NoSuchVersion: the specified version does not exist")
	}
	return io.NopCloser(strings.NewReader(body)), nil
}

func (s versionedShelf) DeleteVersion(_ context.Context, _, versionID string) error {
	delete(s.versions, versionID)
	return nil
}

// What is authenticated is the version the copy wrote. The key is only a pointer:
// it can show a later upload, or nothing behind a delete marker, while the bytes
// this backup wrote are still there, and it can show the right bytes while the
// recorded version is not available.
func TestTheVersionACopyRecordedIsTheOneAuthenticated(t *testing.T) {
	digest := cipherDigest(t, lostSourceCiphertext)
	versioned := Location{Kind: "dest", DestID: replicaDestID, Status: LocationIncomplete, VersionID: recordedVersion}
	byKey := Location{Kind: "dest", DestID: replicaDestID, Status: LocationIncomplete}
	cases := []struct {
		name       string
		atTheKey   string
		versions   map[string]string
		recorded   Location
		wantSHA256 string
		found      remoteArchive
	}{
		{"the recorded version under a later upload", "a later upload under the same key", map[string]string{recordedVersion: lostSourceCiphertext}, versioned, digest, remoteArchiveIntact},
		{"the recorded version behind a delete marker", "", map[string]string{recordedVersion: lostSourceCiphertext}, versioned, digest, remoteArchiveIntact},
		{"a recorded version holding other bytes", lostSourceCiphertext, map[string]string{recordedVersion: "other bytes"}, versioned, digest, remoteArchiveDamaged},
		{"an unavailable version, though the key answers", lostSourceCiphertext, map[string]string{}, versioned, digest, remoteArchiveUnread},
		{"an unavailable version behind a delete marker", "", map[string]string{}, versioned, digest, remoteArchiveUnread},
		{"no version on record and the right bytes", lostSourceCiphertext, nil, byKey, digest, remoteArchiveIntact},
		{"no version on record and other bytes", "other bytes", nil, byKey, digest, remoteArchiveDamaged},
		{"no version on record and nothing there", "", nil, byKey, digest, remoteArchiveGone},
		{"no digest on record", "bytes nothing can be compared with", nil, byKey, "", remoteArchiveIntact},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			local, err := storage.NewLocal(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if c.atTheKey != "" {
				if _, err := local.Put(ctx, lockArchiveKey, strings.NewReader(c.atTheKey)); err != nil {
					t.Fatal(err)
				}
			}
			shelf := versionedShelf{Backend: local, versions: c.versions}

			found, err := inspectRemoteArchive(ctx, pinnedToVersion(shelf, lockArchiveKey, c.recorded.VersionID), lockArchiveKey, c.recorded, c.wantSHA256)

			if found != c.found {
				t.Fatalf("found %d, want %d (%v)", found, c.found, err)
			}
			if unread := found == remoteArchiveUnread; unread != (err != nil) {
				t.Fatalf("only an archive that went unread carries a reason: %v", err)
			}
		})
	}
}

// With the source gone, what a destination was found to hold decides the record:
// damage and absence end the retries, an unavailable version does not, and bytes
// that are still there keep the version and the lock they are under.
func TestWhatACopyRecordsWhenItCannotBeFinishedWithoutItsSource(t *testing.T) {
	lockedUntil := time.Now().Add(10 * 24 * time.Hour).Unix()
	cases := []struct {
		name      string
		found     remoteArchive
		status    string
		gaveUp    bool
		holdsData bool
		says      string
	}{
		{"remote damaged", remoteArchiveDamaged, LocationIncomplete, true, true, "does not match"},
		{"remote gone", remoteArchiveGone, "failed", true, false, "no longer holds"},
		{"version unavailable", remoteArchiveUnread, LocationIncomplete, false, true, "could not be read"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			settled := settledWithoutSource(lockedIncompleteCopy(lockedUntil), replicaCopy("failed"), c.found, errors.New("NoSuchVersion"))

			if settled.Status != c.status || settled.GaveUp != c.gaveUp || !strings.Contains(settled.Detail, c.says) {
				t.Fatalf("recorded %+v", settled)
			}
			keptIdentity := settled.VersionID == recordedVersion && settled.Immutable && settled.LockUntil == lockedUntil
			if keptIdentity != c.holdsData {
				t.Fatalf("version and lock kept = %v, want %v: %+v", keptIdentity, c.holdsData, settled)
			}
			if settled.DestID != replicaDestID || settled.Kind != "dest" {
				t.Fatalf("the record names another copy: %+v", settled)
			}
		})
	}
}

// The decision on a destination that keeps versions: an unavailable version is not
// answered by the key, even when the key shows the right bytes, and it is no
// verdict on the copy either. It stays on record as the version it is.
func TestAnUnavailableVersionLeavesTheCopyOnRecord(t *testing.T) {
	e, _, _, _ := lockTestEngine(t)
	ctx := context.Background()
	local, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := local.Put(ctx, lockArchiveKey, strings.NewReader(lostSourceCiphertext)); err != nil {
		t.Fatal(err)
	}
	lockedUntil := time.Now().Add(10 * 24 * time.Hour).Unix()
	plan := repairPlan{
		holding:    map[string]Location{replicaDestID: lockedIncompleteCopy(lockedUntil)},
		sourceGone: true,
		wantSHA256: cipherDigest(t, lostSourceCiphertext),
	}
	versionUnavailable := versionedShelf{Backend: local, versions: map[string]string{}}
	versionThere := versionedShelf{Backend: local, versions: map[string]string{recordedVersion: lostSourceCiphertext}}

	settled, stuck := e.stuckWithoutSource(ctx, replicaBackupID, versionUnavailable, lockArchiveKey, plan, replicaCopy("failed"))
	if !stuck || settled.Status != LocationIncomplete || settled.GaveUp {
		t.Fatalf("an unavailable version is neither finished nor given up: stuck %v, %+v", stuck, settled)
	}
	if settled.VersionID != recordedVersion || !settled.Immutable || settled.LockUntil != lockedUntil {
		t.Fatalf("the copy forgot the version and the lock it is under: %+v", settled)
	}

	if _, stuck := e.stuckWithoutSource(ctx, replicaBackupID, versionThere, lockArchiveKey, plan, replicaCopy("failed")); stuck {
		t.Fatal("once the recorded version reads and matches, the copy can be finished")
	}

	plan.sourceGone = false
	if _, stuck := e.stuckWithoutSource(ctx, replicaBackupID, versionUnavailable, lockArchiveKey, plan, replicaCopy("failed")); stuck {
		t.Fatal("while the local archive exists nothing is read back, and the send goes on as before")
	}
}
