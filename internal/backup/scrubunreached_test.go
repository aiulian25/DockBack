package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dockback/internal/notify"
	"dockback/internal/storage"
	"dockback/internal/store"
)

// A check that cannot reach the copy it was to read has found nothing out about
// the archive. It used to be recorded as a failed check all the same, and since a
// check of an adopted backup's one copy became the backup's verdict, that called a
// backup failed for an outage of its destination, and retention prunes a failed
// backup once a newer one exists. These tests hold a check that got no answer from
// the store to saying nothing of the backup, and every check that did get one to
// being the finding it always was.

const (
	saidInTheAlertOfAnUnreachedCopy = "could not be reached"
	saidInTheLogOfAnUnreachedCopy   = "could not reach"
	saidOfACopyThatWasReadAndIsBad  = "no longer verifies"
	anotherBackupsArchiveKey        = "node2/db/2026-01-01_00-00-00_other.dback"
)

// stopAnswering makes the folder a local backend is rooted at refuse to say what
// it holds under the node's directory: a read and a question both fail, and
// neither with "it is not there". A share whose server has stopped answering
// behaves the same way. It returns what puts the folder back.
func stopAnswering(t *testing.T, root string) (answerAgain func()) {
	t.Helper()
	held := filepath.Join(root, adoptedNodeID)
	aside := held + ".aside"
	if err := os.Rename(held, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(held, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.Remove(held); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(aside, held); err != nil {
			t.Fatal(err)
		}
	}
}

// unreached checks the adopted backup's copy and fails the test unless the check
// ended as one that never reached it.
func (a *adoptedBackup) unreached(t *testing.T) *VerificationReport {
	t.Helper()
	report := a.checkItsCopy(t)
	if report.OK || !report.copyUnreached() {
		t.Fatalf("the test is void: want a check that could not reach the copy, got %s", report.Summary())
	}
	return report
}

// keptHere makes the fixture a backup made on this instance: its archive is in the
// engine's own store, and that is the one copy on record.
func (a *adoptedBackup) keptHere(t *testing.T) {
	t.Helper()
	if _, err := a.engine.Storage.Put(context.Background(), adoptedArchiveKey, bytes.NewReader(a.ciphertext)); err != nil {
		t.Fatal(err)
	}
	a.revise(t, func(row *store.Backup) { row.LocationsJSON = mustJSON([]Location{localCopy()}) })
}

func (a *adoptedBackup) checkTheLocalArchive(t *testing.T) *VerificationReport {
	t.Helper()
	return a.engine.Scrub(context.Background(), a.row(t), sourceLocal)
}

var errLinkDropped = errors.New("the link to the store dropped")

// falteringStore is a store that serves the archive whole for a number of reads
// and fails the read after those: it refuses to open it, or breaks it part-way.
// Asked whether the archive is there, it answers, or gives no answer when silent
// is set.
type falteringStore struct {
	storage.Backend
	wholeReads         int
	refusesToOpen      bool
	servedBeforeItDrop int
	silent             bool
	reads              int
}

func (s *falteringStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	body, err := s.Backend.Get(ctx, key)
	if err != nil || key != adoptedArchiveKey {
		return body, err
	}
	s.reads++
	if s.reads <= s.wholeReads {
		return body, nil
	}
	if s.refusesToOpen {
		body.Close()
		return nil, errLinkDropped
	}
	return &brokenPartWay{ReadCloser: body, left: s.servedBeforeItDrop}, nil
}

func (s *falteringStore) Stat(ctx context.Context, key string) (int64, bool, error) {
	if s.silent {
		return 0, false, errLinkDropped
	}
	return s.Backend.Stat(ctx, key)
}

// brokenPartWay serves left bytes of a read and then fails it.
type brokenPartWay struct {
	io.ReadCloser
	left int
}

func (b *brokenPartWay) Read(into []byte) (int, error) {
	if b.left == 0 {
		return 0, errLinkDropped
	}
	if len(into) > b.left {
		into = into[:b.left]
	}
	read, err := b.ReadCloser.Read(into)
	b.left -= read
	return read, err
}

func TestACheckThatCouldNotReachAnAdoptedBackupsCopyGivesNoVerdict(t *testing.T) {
	earlierVerdicts := []struct {
		name   string
		reach  func(t *testing.T, adopted *adoptedBackup)
		wanted string
	}{
		{"never checked", func(*testing.T, *adoptedBackup) {}, "unverified"},
		{"verified by its last check", func(t *testing.T, adopted *adoptedBackup) { adopted.passedItsCheck(t) }, verifiedOK},
		{"failed by its last check", func(t *testing.T, adopted *adoptedBackup) {
			adopted.revise(t, func(row *store.Backup) { row.Verified = verifiedFailed })
		}, verifiedFailed},
	}
	for _, earlier := range earlierVerdicts {
		t.Run(earlier.name, func(t *testing.T) {
			adopted := newAdoptedBackup(t)
			earlier.reach(t, adopted)
			before := adopted.row(t)
			if before.Verified != earlier.wanted {
				t.Fatalf("the fixture is void: the backup is %q, want %q", before.Verified, earlier.wanted)
			}
			answerAgain := stopAnswering(t, adopted.destDir)
			defer answerAgain()

			adopted.unreached(t)

			after := adopted.row(t)
			if after.Verified != before.Verified {
				t.Errorf("a check that read nothing changed the backup from %q to %q", before.Verified, after.Verified)
			}
			if after.LastVerifiedAt != before.LastVerifiedAt || after.VerificationJSON != before.VerificationJSON {
				t.Errorf("a check that read nothing replaced the last one that did: last verified at %d, was %d", after.LastVerifiedAt, before.LastVerifiedAt)
			}
			onRecord := adopted.copyOnRecord(t)
			if onRecord.VerifiedAt == 0 || onRecord.VerifyOK == nil || *onRecord.VerifyOK {
				t.Errorf("the copy must still be stamped with a check that did not pass, as it always was: %+v", onRecord)
			}
		})
	}
}

func TestACopyThatAnswersAgainGetsItsVerdictFromTheNextCheck(t *testing.T) {
	adopted := newAdoptedBackup(t)
	answerAgain := stopAnswering(t, adopted.destDir)
	adopted.unreached(t)
	answerAgain()

	adopted.passedItsCheck(t)

	if checked := adopted.row(t); checked.Verified != verifiedOK {
		t.Errorf("the copy was read through, and the backup is called %q", checked.Verified)
	}
	if !passedOnRecord(adopted.copyOnRecord(t)) {
		t.Errorf("the copy is still recorded as not passed: %+v", adopted.copyOnRecord(t))
	}
}

func TestAnUnreachedCopyIsReportedAsNotReachedAndNotAsDamaged(t *testing.T) {
	adopted := newAdoptedBackup(t)
	var alertKinds, alertBodies, logged []string
	adopted.engine.Notify = func(kind, _, body string) {
		alertKinds = append(alertKinds, kind)
		alertBodies = append(alertBodies, body)
	}
	adopted.engine.Log = func(_, _, line string) { logged = append(logged, line) }
	defer stopAnswering(t, adopted.destDir)()

	adopted.unreached(t)

	if len(alertKinds) != 1 || alertKinds[0] != notify.KindScrubFailed {
		t.Fatalf("alerts = %q, want the one a scrub that did not pass raises", alertKinds)
	}
	if !strings.Contains(alertBodies[0], saidInTheAlertOfAnUnreachedCopy) {
		t.Errorf("the alert does not say the copy was not reached: %q", alertBodies[0])
	}
	runLog := strings.Join(logged, "\n")
	if !strings.Contains(runLog, saidInTheLogOfAnUnreachedCopy) {
		t.Errorf("the run log does not say the copy was not reached: %q", logged)
	}
	if said := alertBodies[0] + "\n" + runLog; strings.Contains(said, saidOfACopyThatWasReadAndIsBad) {
		t.Errorf("a copy nothing was read of is reported as one that no longer verifies: %q", said)
	}
}

// The store answers that the archive is there, and it does not read: a finding
// about the copy, as it always was.
func TestACopyThatIsThereAndDoesNotReadIsStillAFailedCheck(t *testing.T) {
	adopted := newAdoptedBackup(t)
	adopted.passedItsCheck(t)
	var alertBodies []string
	adopted.engine.Notify = func(_, _, body string) { alertBodies = append(alertBodies, body) }
	archive := filepath.Join(adopted.destDir, adoptedArchiveKey)
	if err := os.Remove(archive); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(archive, 0o700); err != nil {
		t.Fatal(err)
	}

	report := adopted.checkItsCopy(t)

	if report.copyUnreached() || outcomeOf(report, checkCiphertextReadable) != "failed" {
		t.Fatalf("the test is void: want a copy that is there and does not read, got %s", report.Summary())
	}
	if unread := adopted.row(t); unread.Verified != verifiedFailed {
		t.Errorf("its only copy does not read, and the backup is still called %q", unread.Verified)
	}
	if len(alertBodies) != 1 || !strings.Contains(alertBodies[0], saidOfACopyThatWasReadAndIsBad) {
		t.Errorf("the alert must say the copy no longer verifies: %q", alertBodies)
	}
}

func TestADestinationDockBackCanNoLongerOpenGivesNoVerdict(t *testing.T) {
	adopted := newAdoptedBackup(t)
	adopted.passedItsCheck(t)
	if err := adopted.engine.Store.DeleteDestination(adoptedDestID); err != nil {
		t.Fatal(err)
	}

	adopted.unreached(t)

	if after := adopted.row(t); after.Verified != verifiedOK {
		t.Errorf("a check that read nothing changed the backup to %q", after.Verified)
	}
}

func TestACheckThatCouldNotReachTheLocalArchiveGivesNoVerdict(t *testing.T) {
	e, st, _, localDir := lockTestEngine(t)
	ctx := context.Background()
	if _, err := e.Storage.Put(ctx, lockArchiveKey, strings.NewReader("ciphertext-bytes")); err != nil {
		t.Fatal(err)
	}
	seeded := storedBackup(t, e, st, replicaManifest(t), []Location{localCopy()})
	seeded.Verified = verifiedOK
	if err := st.UpdateBackup(seeded); err != nil {
		t.Fatal(err)
	}
	defer stopAnswering(t, localDir)()

	report := e.Scrub(ctx, catalogRow(t, st), sourceLocal)

	if !report.copyUnreached() {
		t.Fatalf("the test is void: want a check that could not reach the local archive, got %s", report.Summary())
	}
	if after := catalogRow(t, st); after.Verified != verifiedOK || after.LastVerifiedAt != 0 {
		t.Errorf("a check that read nothing changed the backup: %q, last verified at %d", after.Verified, after.LastVerifiedAt)
	}
	if read := recordedLocalCopy(t, e, st); read.VerifyOK == nil || *read.VerifyOK {
		t.Errorf("the local copy must be stamped with a check that did not pass: %+v", read)
	}
}

// membersBodySpansFrames is a member too large for one encrypted frame and too
// random to compress, so a read that drops half-way has found the member and is
// still reading its body.
const membersBodySpansFrames = 3 << 20

func bodyThatSpansFrames(t *testing.T) []byte {
	t.Helper()
	body := make([]byte, membersBodySpansFrames)
	if _, err := rand.Read(body); err != nil {
		t.Fatal(err)
	}
	return body
}

// readBreak is one stage of a check at which the store fails a read of the archive.
type readBreak struct {
	name     string
	contents archiveContents
	// wholeReads is how many reads of the archive are served before the one that fails.
	wholeReads    int
	refusesToOpen bool
	// servedHalf serves half the archive before the read drops; otherwise none of it.
	servedHalf bool
	// fails is the check the break fails when the store still answers, and saidOf
	// is what that check then says first.
	fails  string
	saidOf string
}

const (
	duringTheHash = 0
	afterTheHash  = 1
)

// breaksACheck runs a check the store breaks at stage, with the store then silent
// or answering, and holds the backup to the verdict that follows.
func (stage readBreak) breaksACheck(t *testing.T, silent bool) {
	made := newAdoptedBackupHolding(t, stage.contents)
	made.keptHere(t)
	if report := made.checkTheLocalArchive(t); !report.OK || !report.readTheContents() {
		t.Fatalf("the fixture is void: the local archive did not pass its check: %s", report.Summary())
	}
	before := made.row(t)
	served := 0
	if stage.servedHalf {
		served = len(made.ciphertext) / 2
	}
	made.engine.Storage = &falteringStore{
		Backend: made.engine.Storage, wholeReads: stage.wholeReads, refusesToOpen: stage.refusesToOpen,
		servedBeforeItDrop: served, silent: silent,
	}

	report := made.checkTheLocalArchive(t)

	if report.OK || report.copyUnreached() != silent {
		t.Fatalf("unreached = %v, want %v: %s", report.copyUnreached(), silent, report.Summary())
	}
	failed := stage.fails
	if silent {
		failed = checkCopyReachable
	}
	if said := report.Summary(); !strings.HasPrefix(said, failed+": "+stage.saidOf) {
		t.Fatalf("the test is void: the read did not break where it was meant to: %s", said)
	}
	wanted := verifiedFailed
	if silent {
		wanted = before.Verified
	}
	if after := made.row(t); after.Verified != wanted {
		t.Errorf("the backup is called %q, want %q", after.Verified, wanted)
	}
}

// A store can stop answering after the check has begun: while the stored bytes are
// hashed, or later, while the archive is opened again, decrypted and walked.
// Whichever read it breaks, the store is asked whether the archive is there, and
// only its silence makes the break no finding.
func TestAReadThatBreaksIsAFindingOnlyWhenTheStoreStillAnswers(t *testing.T) {
	stages := []readBreak{
		{name: "the stored bytes are being hashed", contents: smallestArchive, wholeReads: duringTheHash, servedHalf: true, fails: checkCiphertextReadable},
		{name: "the archive is opened a second time", contents: smallestArchive, wholeReads: afterTheHash, refusesToOpen: true, fails: checkArchiveOpen},
		{name: "its compression is being set up", contents: archiveContents{algorithm: algoGzip, member: smallestArchive.member}, wholeReads: afterTheHash, fails: checkDecompress},
		{name: "its next member is being found", contents: smallestArchive, wholeReads: afterTheHash, servedHalf: true, fails: checkArchiveComplete},
		{name: "a member's body is being read", contents: archiveContents{member: bodyThatSpansFrames(t)}, wholeReads: afterTheHash, servedHalf: true, fails: checkArchiveComplete, saidOf: "manifest.json: "},
	}
	for _, stage := range stages {
		t.Run(stage.name+", and the store is silent", func(t *testing.T) { stage.breaksACheck(t, true) })
		t.Run(stage.name+", and the store answers", func(t *testing.T) { stage.breaksACheck(t, false) })
	}
}

// A new backup has no earlier verdict to keep. Its first check is the run's own
// read-back of what it has just stored, and one that did not reach the archive
// leaves the backup failed as it always did: never read, and so not counted as a
// generation or sent offsite until a later check reads it.
func TestANewBackupsFirstCheckThatCouldNotReachItsArchiveStillFailsIt(t *testing.T) {
	made := newAdoptedBackup(t)
	made.keptHere(t)
	made.engine.Storage = &falteringStore{Backend: made.engine.Storage, silent: true}
	row := made.row(t)
	manifest := &Manifest{}
	if err := json.Unmarshal([]byte(row.ManifestJSON), manifest); err != nil {
		t.Fatal(err)
	}

	made.engine.verifyCapture(context.Background(), row, manifest, adoptedTargetName, adoptedNodeID)

	after := made.row(t)
	if !strings.Contains(after.VerificationJSON, checkCopyReachable) {
		t.Fatalf("the test is void: the first check reached the archive: %s", after.VerificationJSON)
	}
	if after.Verified != verifiedFailed {
		t.Errorf("a backup that was never read back is called %q", after.Verified)
	}
}

// versionedCopyOnRecord stores a backup whose one copy is on the fake bucket, and
// records it as verified, the way a check of that copy would have.
func versionedCopyOnRecord(t *testing.T, e *Engine) *store.Backup {
	t.Helper()
	backend, err := e.backendForLocation(Location{Kind: "dest", DestID: "d-s3"})
	if err != nil {
		t.Fatal(err)
	}
	row := remoteOnlyBackup(t, e, backend, "not a real archive")
	row.Verified = verifiedOK
	storeBackup(t, e, row)
	return row
}

func TestABucketThatDoesNotAnswerGivesNoVerdict(t *testing.T) {
	e, bucket, _ := versionedEngine(t, 0)
	row := versionedCopyOnRecord(t, e)
	bucket.Close()

	report := e.Scrub(context.Background(), row, "d-s3")

	if !report.copyUnreached() {
		t.Fatalf("the test is void: want a check that could not reach the bucket, got %s", report.Summary())
	}
	after, err := e.Store.GetBackup(row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Verified != verifiedOK {
		t.Errorf("a bucket that did not answer changed the backup to %q", after.Verified)
	}
}

// A read that ran out of time is a finding, as it always was: the store is not
// asked on a context that has ended, so its silence is not taken for an outage.
func TestACheckThatRanOutOfTimeIsStillAFinding(t *testing.T) {
	e, _, _ := versionedEngine(t, 0)
	row := versionedCopyOnRecord(t, e)
	outOfTime, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	report := e.Scrub(outOfTime, row, "d-s3")

	if report.OK || report.copyUnreached() {
		t.Fatalf("a read that ran out of time must fail as a read, got %s", report.Summary())
	}
	after, err := e.Store.GetBackup(row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Verified != verifiedFailed {
		t.Errorf("verified = %q, want the verdict a read that ran out of time has always given", after.Verified)
	}
}

// A folder on a drive that is not mounted is there, and empty. It answers that the
// archive is not there, which a check took for an archive that had gone. These
// tests hold "not there" from a folder that holds nothing at all to being no answer
// about the archive, and "not there" from a folder that holds anything else to
// being the finding it always was.

// unmount makes a folder look as it does when the drive it is on is not mounted:
// everything in it is moved aside. It returns what mounts the drive again.
func unmount(t *testing.T, root string) (mountAgain func()) {
	t.Helper()
	aside := t.TempDir()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("the test is void: the folder holds nothing to begin with")
	}
	for _, entry := range entries {
		if err := os.Rename(filepath.Join(root, entry.Name()), filepath.Join(aside, entry.Name())); err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		t.Helper()
		for _, entry := range entries {
			if err := os.Rename(filepath.Join(aside, entry.Name()), filepath.Join(root, entry.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestAFolderDestinationWhoseDriveIsNotMountedGivesNoVerdict(t *testing.T) {
	adopted := newAdoptedBackup(t)
	adopted.passedItsCheck(t)
	before := adopted.row(t)
	mountAgain := unmount(t, adopted.destDir)

	report := adopted.checkItsCopy(t)

	if report.OK || !report.copyUnreached() {
		t.Errorf("a folder that holds nothing was taken at its word: %s", report.Summary())
	}
	after := adopted.row(t)
	if after.Verified != verifiedOK || after.LastVerifiedAt != before.LastVerifiedAt || after.VerificationJSON != before.VerificationJSON {
		t.Errorf("a drive that was not mounted changed the backup: %q, last verified at %d, was %d", after.Verified, after.LastVerifiedAt, before.LastVerifiedAt)
	}

	mountAgain()
	adopted.passedItsCheck(t)
	if !passedOnRecord(adopted.copyOnRecord(t)) {
		t.Errorf("the drive is mounted again, and the copy is still recorded as not passed: %+v", adopted.copyOnRecord(t))
	}
}

func TestALocalArchiveWhoseDriveIsNotMountedGivesNoVerdict(t *testing.T) {
	e, st, _, localDir := lockTestEngine(t)
	ctx := context.Background()
	if _, err := e.Storage.Put(ctx, lockArchiveKey, strings.NewReader("ciphertext-bytes")); err != nil {
		t.Fatal(err)
	}
	seeded := storedBackup(t, e, st, replicaManifest(t), []Location{localCopy()})
	seeded.Verified = verifiedOK
	if err := st.UpdateBackup(seeded); err != nil {
		t.Fatal(err)
	}
	unmount(t, localDir)

	report := e.Scrub(ctx, catalogRow(t, st), sourceLocal)

	if report.OK || !report.copyUnreached() {
		t.Errorf("a folder that holds nothing was taken at its word: %s", report.Summary())
	}
	if after := catalogRow(t, st); after.Verified != verifiedOK || after.LastVerifiedAt != 0 {
		t.Errorf("a drive that was not mounted changed the backup: %q, last verified at %d", after.Verified, after.LastVerifiedAt)
	}
}

// The folder still holds another backup, so the drive is there and the archive is
// gone from it: a finding, as it always was.
func TestAnArchiveGoneFromAFolderThatHoldsOtherThingsIsStillAFailedCheck(t *testing.T) {
	adopted := newAdoptedBackup(t)
	adopted.passedItsCheck(t)
	if _, err := adopted.destination.Put(context.Background(), anotherBackupsArchiveKey, strings.NewReader("another backup")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(adopted.destDir, adoptedNodeID)); err != nil {
		t.Fatal(err)
	}

	report := adopted.checkItsCopy(t)

	if report.OK || report.copyUnreached() {
		t.Fatalf("the test is void: want an archive that is gone from a folder that is there, got %s", report.Summary())
	}
	if gone := adopted.row(t); gone.Verified != verifiedFailed {
		t.Errorf("its only copy is gone, and the backup is still called %q", gone.Verified)
	}
}

// storeThatAnswers answers the question a failed read asks as it is told to: the
// archive is there or not, or no answer at all.
type storeThatAnswers struct {
	storage.Backend
	there    bool
	noAnswer error
}

func (s storeThatAnswers) Stat(context.Context, string) (int64, bool, error) {
	return 0, s.there, s.noAnswer
}

// folderThatAnswers is such a store that is a folder: it can also be asked whether
// it holds anything at all.
type folderThatAnswers struct {
	storeThatAnswers
	holdsNothing bool
	cannotSay    error
}

func (f folderThatAnswers) HoldsNothing(context.Context) (bool, error) {
	return f.holdsNothing, f.cannotSay
}

func TestWhatAFailedReadIsTakenFor(t *testing.T) {
	const aFinding = checkCiphertextReadable
	gone, there := storeThatAnswers{}, storeThatAnswers{there: true}
	silent := storeThatAnswers{noAnswer: errLinkDropped}
	reads := []struct {
		name     string
		store    storage.Backend
		timeIsUp bool
		wanted   string
	}{
		{"a bucket says the archive is gone", gone, false, aFinding},
		{"a bucket says the archive is there", there, false, aFinding},
		{"a store gives no answer", silent, false, checkCopyReachable},
		{"a folder says the archive is gone, and holds other things", folderThatAnswers{storeThatAnswers: gone}, false, aFinding},
		{"a folder says the archive is gone, and holds nothing at all", folderThatAnswers{storeThatAnswers: gone, holdsNothing: true}, false, checkCopyReachable},
		{"a folder says the archive is gone, and cannot say what it holds", folderThatAnswers{storeThatAnswers: gone, cannotSay: errLinkDropped}, false, checkCopyReachable},
		{"a folder says the archive is there", folderThatAnswers{storeThatAnswers: there, holdsNothing: true}, false, aFinding},
		{"a store gives no answer once the check's time is up", silent, true, aFinding},
	}
	for _, read := range reads {
		t.Run(read.name, func(t *testing.T) {
			deadline := time.Now().Add(time.Hour)
			if read.timeIsUp {
				deadline = time.Now().Add(-time.Second)
			}
			ctx, cancel := context.WithDeadline(context.Background(), deadline)
			defer cancel()

			if got := readFailure(ctx, read.store, adoptedArchiveKey, aFinding); got != read.wanted {
				t.Errorf("taken for %q, want %q", got, read.wanted)
			}
		})
	}
}
