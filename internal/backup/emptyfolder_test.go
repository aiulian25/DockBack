package backup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dockback/internal/storage"
	"dockback/internal/store"
)

// A folder on a drive that is not mounted is there, and empty. A send into it
// succeeded, beside the drive and not on it, and from then on the folder no longer
// looked unmounted. These tests hold a send to writing nothing into a folder that
// holds nothing at all while the catalog records backups in it, and to going
// through once the folder holds anything.

const (
	folderDestinationID = "folder"
	heldBackupID        = "bk-held"
	heldArchiveKey      = "node1/web/2026-01-01_00-00-00_held.dback"
	nextBackupID        = "bk-next"
	nextArchiveKey      = "node1/web/2026-01-02_00-00-00_next.dback"
	destinationInError  = "error"

	saidOfAFolderThatHoldsNothing = "holds nothing at all"
	saidWhenTheCatalogIsSilent    = "the catalog could not say"
	fileAnOwnerPutThere           = "the-folder-was-emptied-on-purpose"

	manifestsNotSealed = "false"
	heldBackupMadeAt   = 1
	nextBackupMadeAt   = 2
	whenItsCheckFailed = 1
	readableByItsOwner = 0o600
	uploadFailed       = "failed"
	uploadPutOff       = "deferred"
	backupOnRecordID   = "bk-%d"
	archiveOnRecordKey = "node1/web/%d.dback"
)

// folderInUse is a folder destination holding one backup that was sent to it, and
// a second backup stored here that has not been sent yet.
type folderInUse struct {
	engine *Engine
	store  *store.Store
	folder string
}

func newFolderInUse(t *testing.T) *folderInUse {
	t.Helper()
	e, st, key, _ := lockTestEngine(t)
	fastMirrorRetries(t)
	inUse := &folderInUse{engine: e, store: st, folder: t.TempDir()}
	sealDest(t, st, key, folderDestinationID, inUse.folder, manifestsNotSealed)
	addGeneration(t, e, st, drainGeneration{id: heldBackupID, archiveKey: heldArchiveKey, createdAt: heldBackupMadeAt, locations: []Location{localOnly()}})
	if sent := inUse.sendNow(t, heldBackupID); sent.Outcome != SendPublished {
		t.Fatalf("the fixture needs a backup the folder holds, got %+v", sent)
	}
	addGeneration(t, e, st, drainGeneration{id: nextBackupID, archiveKey: nextArchiveKey, createdAt: nextBackupMadeAt, locations: []Location{localOnly()}})
	return inUse
}

// sendNow is "Send offsite now" for one backup.
func (f *folderInUse) sendNow(t *testing.T, backupID string) SendResult {
	t.Helper()
	results, err := f.engine.MirrorExisting(context.Background(), backupID, []string{folderDestinationID}, true)
	if err != nil {
		t.Fatal(err)
	}
	return onlyResult(t, results)
}

// sendAsANewBackupDoes is the send a backup run makes of what it has just stored.
func (f *folderInUse) sendAsANewBackupDoes(t *testing.T, backupID string) SendResult {
	t.Helper()
	b, err := f.store.GetBackup(backupID)
	if err != nil {
		t.Fatal(err)
	}
	sent := onlyDest(t, f.engine.mirror(context.Background(), b.ID, b.StorageKey, []byte(b.ManifestJSON), nil, false, false, repairPlan{}))
	return SendResult{DestID: sent.DestID, Name: sent.Name, Outcome: outcomeOfCopy(sent), Detail: sent.Detail}
}

func (f *folderInUse) holds(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(f.folder)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func (f *folderInUse) destinationStatus(t *testing.T) string {
	t.Helper()
	destination, err := f.store.GetDestination(folderDestinationID)
	if err != nil {
		t.Fatal(err)
	}
	return destination.Status
}

// holdAnotherBackup puts another backup's archive in a destination's folder, so
// that the folder is one that holds something.
func holdAnotherBackup(t *testing.T, destinationDir string) {
	t.Helper()
	folder, err := storage.NewLocal(destinationDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := folder.Put(context.Background(), anotherBackupsArchiveKey, strings.NewReader("another backup")); err != nil {
		t.Fatal(err)
	}
}

func TestNothingIsSentIntoAFolderWhoseDriveIsNotMounted(t *testing.T) {
	sends := []struct {
		name string
		send func(*folderInUse, *testing.T, string) SendResult
	}{
		{"send offsite now", (*folderInUse).sendNow},
		{"a new backup's own send", (*folderInUse).sendAsANewBackupDoes},
	}
	for _, way := range sends {
		t.Run(way.name, func(t *testing.T) {
			inUse := newFolderInUse(t)
			mountAgain := unmount(t, inUse.folder)

			refused := way.send(inUse, t, nextBackupID)

			if written := inUse.holds(t); len(written) != 0 {
				t.Fatalf("the send wrote into a folder that held nothing: %v", written)
			}
			if refused.Outcome != SendFailed || !strings.Contains(refused.Detail, saidOfAFolderThatHoldsNothing) {
				t.Errorf("want a copy that failed and says the folder holds nothing, got %+v", refused)
			}
			if status := inUse.destinationStatus(t); status != destinationInError {
				t.Errorf("the destination's status is %q, want %q", status, destinationInError)
			}

			mountAgain()
			if sent := inUse.sendNow(t, nextBackupID); sent.Outcome != SendPublished {
				t.Fatalf("with the drive back the send goes through, got %+v", sent)
			}
			if !onDisk(inUse.folder, nextArchiveKey) || !onDisk(inUse.folder, heldArchiveKey) {
				t.Error("the drive does not hold both backups")
			}
		})
	}
}

// A copy that failed its check is sent again by a deliberate send. Into a folder
// that holds nothing, that would be written beside the drive too.
func TestACopyThatFailedItsCheckIsNotReplacedIntoAFolderThatHoldsNothing(t *testing.T) {
	inUse := newFolderInUse(t)
	failedItsCheck := copyOn(t, inUse.engine, inUse.store, heldBackupID, folderDestinationID)
	failedItsCheck.VerifiedAt, failedItsCheck.VerifyOK = whenItsCheckFailed, checked(false)
	recordCopies(t, inUse.store, heldBackupID, []Location{localOnly(), failedItsCheck})
	mountAgain := unmount(t, inUse.folder)

	refused := inUse.sendNow(t, heldBackupID)

	if written := inUse.holds(t); len(written) != 0 {
		t.Fatalf("the send wrote into a folder that held nothing: %v", written)
	}
	if refused.Outcome != SendRefused || !strings.Contains(refused.Detail, saidOfAFolderThatHoldsNothing) {
		t.Errorf("want a copy that was not replaced and says the folder holds nothing, got %+v", refused)
	}
	if kept := copyOn(t, inUse.engine, inUse.store, heldBackupID, folderDestinationID); !kept.awaitsReplacing() {
		t.Errorf("the record of the bytes the drive holds was not kept: %+v", kept)
	}

	mountAgain()
	if sent := inUse.sendNow(t, heldBackupID); sent.Outcome != SendPublished {
		t.Fatalf("with the drive back the copy is replaced, got %+v", sent)
	}
}

// With no local archive left, a copy whose archive is "not there" is given up as
// gone, for good. From a folder that holds nothing at all, that would forget an
// archive the drive still holds.
func TestACopyBeingFinishedIsNotGivenUpWhileItsFolderHoldsNothing(t *testing.T) {
	lost := loseSourceOfAnIncompleteReplica(t)
	e, st := lost.engine, lost.store
	ctx := context.Background()
	mountAgain := unmount(t, lost.destDir)

	if ran := e.DrainOffsite(ctx, time.Now()); ran != 1 {
		t.Fatalf("the incomplete copy is due: ran %d", ran)
	}

	waiting := recordedReplica(t, e, st)
	if waiting.Status != LocationIncomplete || waiting.GaveUp {
		t.Fatalf("an archive the drive still holds was given up as gone: %+v", waiting)
	}
	if !strings.Contains(waiting.Detail, saidOfAFolderThatHoldsNothing) {
		t.Errorf("the copy does not say why it was not finished: %q", waiting.Detail)
	}

	mountAgain()
	afterItsWait := time.Unix(waiting.NextAttemptAt, 0).Add(time.Second)
	if ran := e.DrainOffsite(ctx, afterItsWait); ran != 1 {
		t.Fatalf("the copy is due again: ran %d", ran)
	}
	if finished := recordedReplica(t, e, st); finished.Status != "" || finished.GaveUp {
		t.Errorf("with the drive back the copy is finished, got %+v", finished)
	}
}

// An emptied folder and an unmounted one look the same, so the refusal names the
// way on: put any file in the folder.
func TestAFolderThatWasEmptiedIsSentIntoOnceItHoldsAnything(t *testing.T) {
	inUse := newFolderInUse(t)
	unmount(t, inUse.folder)
	if refused := inUse.sendNow(t, nextBackupID); refused.Outcome != SendFailed {
		t.Fatalf("the test is void: want a send that was refused, got %+v", refused)
	}

	if err := os.WriteFile(filepath.Join(inUse.folder, fileAnOwnerPutThere), nil, readableByItsOwner); err != nil {
		t.Fatal(err)
	}

	if sent := inUse.sendNow(t, nextBackupID); sent.Outcome != SendPublished {
		t.Fatalf("a folder that holds something is sent into, got %+v", sent)
	}
	if !onDisk(inUse.folder, nextArchiveKey) {
		t.Error("the archive is not in the folder")
	}
}

func TestWhatASendIsRefusedFor(t *testing.T) {
	const elsewhereID = "elsewhere"
	onTheFolder := func(change func(*Location)) []Location {
		held := Location{Kind: "dest", DestID: folderDestinationID, Name: folderDestinationID, Type: "local"}
		change(&held)
		return []Location{localOnly(), held}
	}
	finished := onTheFolder(func(*Location) {})
	emptyFolder := folderThatAnswers{holdsNothing: true}
	oneBackup, twoBackups := fmt.Sprintf(refusedEmptyFolder, 1), fmt.Sprintf(refusedEmptyFolder, 2)

	sends := []struct {
		name      string
		store     storage.Backend
		onRecord  [][]Location
		refusedAs string
	}{
		{"a bucket, with a backup on record", storeThatAnswers{}, [][]Location{finished}, ""},
		{"a folder that holds something, with a backup on record", folderThatAnswers{}, [][]Location{finished}, ""},
		{"a folder that cannot say what it holds, with a backup on record", folderThatAnswers{cannotSay: errLinkDropped}, [][]Location{finished}, ""},
		{"an empty folder, with nothing on record", emptyFolder, nil, ""},
		{"an empty folder, with only a backup that is stored here", emptyFolder, [][]Location{{localOnly()}}, ""},
		{"an empty folder, with only an upload that failed", emptyFolder, [][]Location{onTheFolder(func(l *Location) { l.Status = uploadFailed })}, ""},
		{"an empty folder, with only a copy that is put off", emptyFolder, [][]Location{onTheFolder(func(l *Location) { l.Status = uploadPutOff })}, ""},
		{"an empty folder, with only a backup on another destination", emptyFolder, [][]Location{healthyOn(elsewhereID)}, ""},
		{"an empty folder, with an upload that failed here and a copy elsewhere", emptyFolder, [][]Location{append(onTheFolder(func(l *Location) { l.Status = uploadFailed }), healthyOn(elsewhereID)[1])}, ""},
		{"an empty folder, with a finished copy on record", emptyFolder, [][]Location{finished}, oneBackup},
		{"an empty folder, with an archive without its envelope on record", emptyFolder, [][]Location{onTheFolder(func(l *Location) { l.Status = LocationIncomplete })}, oneBackup},
		{"an empty folder, with a copy that failed its check on record", emptyFolder, [][]Location{onTheFolder(func(l *Location) { l.VerifyOK = checked(false) })}, oneBackup},
		{"an empty folder, with two backups on record and one elsewhere", emptyFolder, [][]Location{finished, healthyOn(elsewhereID), finished}, twoBackups},
	}
	for _, send := range sends {
		t.Run(send.name, func(t *testing.T) {
			e, st, _, _ := lockTestEngine(t)
			for index, copies := range send.onRecord {
				addGeneration(t, e, st, drainGeneration{id: fmt.Sprintf(backupOnRecordID, index), archiveKey: fmt.Sprintf(archiveOnRecordKey, index), locations: copies})
			}

			why, refused := e.emptyFolderRefusal(context.Background(), send.store, folderDestinationID)

			if why != send.refusedAs || refused != (send.refusedAs != "") {
				t.Errorf("refused %v, saying %q; want %q", refused, why, send.refusedAs)
			}
		})
	}
}

// With no answer from the catalog there is no telling whether the folder should
// hold anything, and what a send writes into it cannot be taken back.
func TestNothingIsSentIntoAnEmptyFolderTheCatalogCannotSpeakFor(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	why, refused := e.emptyFolderRefusal(context.Background(), folderThatAnswers{holdsNothing: true}, folderDestinationID)

	if !refused || !strings.Contains(why, saidWhenTheCatalogIsSilent) {
		t.Errorf("refused %v, saying %q", refused, why)
	}
}
