package backup

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"dockback/internal/dockercli"
	"dockback/internal/storage"
	"dockback/internal/store"
)

// DockBack's own backups folder is never empty: startup makes the work folder in
// it, with the backups drive mounted or not. So a drive that was not mounted read
// as a folder that held something, a check called every archive on the drive gone,
// and a new backup was written beside the drive. These tests hold the folder to
// reading as one that holds nothing while only DockBack's own folders are in it,
// and a new backup to writing nothing into it while the catalog records backups
// there.

const (
	ownWorkFolder             = ".work"
	ownAppBackupsFolder       = "_app"
	appBackupMadeWithoutDrive = "dockback-app-backup.dbapp"
	nodeWithNoDaemon          = "node1"
	socketNothingListensOn    = "no-daemon.sock"
	stackOnTheNode            = "web"
	volumeOnTheNode           = "data"
	openToItsOwner            = 0o700
	backupThatFailed          = "failed"
	backupStillRunning        = "running"

	saidOfABackupsFolderWithNoBackups = "holds nothing but DockBack's own folders"
)

// writesSeen is the backups folder's store, remembering what was written to it.
type writesSeen struct {
	*storage.Local
	written []string
}

func (w *writesSeen) Put(ctx context.Context, key string, body io.Reader) (int64, error) {
	w.written = append(w.written, key)
	return w.Local.Put(ctx, key, body)
}

// backupsFolderInUse is DockBack's own backups folder as the program sets it up:
// the work folder is in it, and the store looks past that and the app backups'
// folder. One backup's archive is in it, on record as stored here. The node it
// was made on has no daemon behind it, so nothing here reaches one.
type backupsFolderInUse struct {
	engine    *Engine
	store     *store.Store
	masterKey []byte
	folder    string
	seen      *writesSeen
}

func newBackupsFolderInUse(t *testing.T) *backupsFolderInUse {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	local, err := storage.NewLocalWithOwnFolders(folder, ownWorkFolder, ownAppBackupsFolder)
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	registry := dockercli.NewRegistry()
	registry.Set(dockercli.NodeConn{ID: nodeWithNoDaemon, Transport: dockercli.TransportLocalProxy,
		Address: "unix://" + filepath.Join(t.TempDir(), socketNothingListensOn)})
	seen := &writesSeen{Local: local}
	inUse := &backupsFolderInUse{engine: New(st, registry, seen, key, filepath.Join(folder, ownWorkFolder), nil), store: st, masterKey: key, folder: folder, seen: seen}
	inUse.makeTheWorkFolder(t)
	addGeneration(t, inUse.engine, st, drainGeneration{id: heldBackupID, archiveKey: heldArchiveKey, createdAt: heldBackupMadeAt, locations: []Location{localOnly()}})
	seen.written = nil
	return inUse
}

func (f *backupsFolderInUse) makeTheWorkFolder(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll(f.engine.WorkDir, openToItsOwner); err != nil {
		t.Fatal(err)
	}
}

// startWithoutTheDrive makes the folder look as it does once DockBack has started
// with the backups drive not mounted: what is on the drive is out of sight, and
// the work folder that startup makes is there. It returns what mounts the drive.
func (f *backupsFolderInUse) startWithoutTheDrive(t *testing.T) (mountAgain func()) {
	t.Helper()
	putTheDriveBack := unmount(t, f.folder)
	f.makeTheWorkFolder(t)
	return func() {
		t.Helper()
		// A mount hides what was made in the folder beneath it.
		if err := os.Rename(f.engine.WorkDir, filepath.Join(t.TempDir(), ownWorkFolder)); err != nil {
			t.Fatal(err)
		}
		putTheDriveBack()
	}
}

// makeAnAppBackup leaves an app backup in the folder, as the schedule does whether
// the drive is there or not.
func (f *backupsFolderInUse) makeAnAppBackup(t *testing.T) {
	t.Helper()
	appBackups := filepath.Join(f.folder, ownAppBackupsFolder)
	if err := os.MkdirAll(appBackups, openToItsOwner); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appBackups, appBackupMadeWithoutDrive), []byte("app backup"), readableByItsOwner); err != nil {
		t.Fatal(err)
	}
}

func (f *backupsFolderInUse) putAFileIn(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.folder, fileAnOwnerPutThere), nil, readableByItsOwner); err != nil {
		t.Fatal(err)
	}
}

func namesIn(t *testing.T, folder string) []string {
	t.Helper()
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func (f *backupsFolderInUse) heldBackup(t *testing.T) *store.Backup {
	t.Helper()
	held, err := f.store.GetBackup(heldBackupID)
	if err != nil {
		t.Fatal(err)
	}
	return held
}

func (f *backupsFolderInUse) passedItsCheck(t *testing.T) {
	t.Helper()
	held := f.heldBackup(t)
	held.Verified = verifiedOK
	if err := f.store.UpdateBackup(held); err != nil {
		t.Fatal(err)
	}
}

// stillToBeSent adds a folder destination elsewhere that the held backup has yet
// to be sent to, and returns that destination's folder.
func (f *backupsFolderInUse) stillToBeSent(t *testing.T) (destinationDir string) {
	t.Helper()
	destinationDir = t.TempDir()
	sealDest(t, f.store, f.masterKey, folderDestinationID, destinationDir, manifestsNotSealed)
	held := f.heldBackup(t)
	held.LocationsJSON = mustJSON(deferredOn(folderDestinationID))
	if err := f.store.UpdateBackup(held); err != nil {
		t.Fatal(err)
	}
	return destinationDir
}

func (f *backupsFolderInUse) preflight() error {
	_, err := f.engine.preflight(context.Background(), nil, Options{}, "", newID())
	return err
}

// waysABackupStarts is each way a new backup begins, up to where it first writes.
var waysABackupStarts = []struct {
	name  string
	start func(*backupsFolderInUse) (backupID string, err error)
}{
	{"a container's backup, at its pre-flight", func(f *backupsFolderInUse) (string, error) { return "", f.preflight() }},
	{"a stack's backup", func(f *backupsFolderInUse) (string, error) {
		return "", f.engine.BackupStackConsistent(context.Background(), nodeWithNoDaemon, stackOnTheNode, Options{}, nil)
	}},
	{"a volume's backup", func(f *backupsFolderInUse) (string, error) {
		return f.engine.Run(context.Background(), nodeWithNoDaemon, Options{NodeID: nodeWithNoDaemon, VolumeOnly: volumeOnTheNode})
	}},
}

func TestNoBackupIsWrittenIntoABackupsFolderWhoseDriveIsNotMounted(t *testing.T) {
	for _, way := range waysABackupStarts {
		t.Run(way.name, func(t *testing.T) {
			inUse := newBackupsFolderInUse(t)
			inUse.startWithoutTheDrive(t)

			backupID, err := way.start(inUse)

			if err == nil || !strings.Contains(err.Error(), saidOfABackupsFolderWithNoBackups) {
				t.Fatalf("the backup was not refused for its folder: %v", err)
			}
			if len(inUse.seen.written) != 0 {
				t.Errorf("written into a folder whose drive is not mounted: %v", inUse.seen.written)
			}
			if held := namesIn(t, inUse.folder); !slices.Equal(held, []string{ownWorkFolder}) {
				t.Errorf("the folder holds %v after a backup that was refused", held)
			}
			if spooled := namesIn(t, inUse.engine.WorkDir); len(spooled) != 0 {
				t.Errorf("the backup began to spool beside the drive: %v", spooled)
			}
			if backupID == "" {
				return
			}
			refused, err := inUse.store.GetBackup(backupID)
			if err != nil {
				t.Fatal(err)
			}
			if refused.Status != backupThatFailed || !strings.Contains(refused.Error, saidOfABackupsFolderWithNoBackups) {
				t.Errorf("the backup is on record as %q, saying %q", refused.Status, refused.Error)
			}
		})
	}
}

// An app backup is made on its schedule whether the drive is there or not, and it
// goes into a folder of its own. That folder says nothing of the drive either.
func TestAnAppBackupMadeWithoutTheDriveDoesNotOpenTheFolder(t *testing.T) {
	inUse := newBackupsFolderInUse(t)
	inUse.startWithoutTheDrive(t)
	inUse.makeAnAppBackup(t)

	err := inUse.preflight()

	if err == nil || !strings.Contains(err.Error(), saidOfABackupsFolderWithNoBackups) {
		t.Errorf("the backup was not refused for its folder: %v", err)
	}
	if len(inUse.seen.written) != 0 {
		t.Errorf("written into a folder whose drive is not mounted: %v", inUse.seen.written)
	}
}

// An emptied folder, a new drive and a new machine under a restored catalog all
// look as an unmounted drive does. The way on is the same for each: the folder is
// taken at its word once it holds anything.
func TestABackupIsWrittenOnceTheBackupsFolderHoldsAnything(t *testing.T) {
	settled := []struct {
		name string
		by   func(t *testing.T, inUse *backupsFolderInUse, mountAgain func())
	}{
		{"the drive is mounted again", func(_ *testing.T, _ *backupsFolderInUse, mountAgain func()) { mountAgain() }},
		{"its owner put a file in it", func(t *testing.T, inUse *backupsFolderInUse, _ func()) { inUse.putAFileIn(t) }},
	}
	for _, way := range settled {
		t.Run(way.name, func(t *testing.T) {
			inUse := newBackupsFolderInUse(t)
			mountAgain := inUse.startWithoutTheDrive(t)
			if err := inUse.preflight(); err == nil {
				t.Fatal("the test is void: a backup into the unmounted folder was not refused")
			}

			way.by(t, inUse, mountAgain)

			if err := inUse.preflight(); err != nil {
				t.Fatalf("a folder that holds something was refused: %v", err)
			}
			if len(inUse.seen.written) == 0 {
				t.Error("pre-flight passed without trying a write")
			}
		})
	}
}

func TestALocalArchiveIsNotFailedWhileDockBackRunsWithoutItsBackupsDrive(t *testing.T) {
	since := []struct {
		name string
		made func(*backupsFolderInUse, *testing.T)
	}{
		{"with only its work folder there", func(*backupsFolderInUse, *testing.T) {}},
		{"with an app backup made since", (*backupsFolderInUse).makeAnAppBackup},
	}
	for _, state := range since {
		t.Run(state.name, func(t *testing.T) {
			inUse := newBackupsFolderInUse(t)
			inUse.passedItsCheck(t)
			inUse.startWithoutTheDrive(t)
			state.made(inUse, t)

			report := inUse.engine.Scrub(context.Background(), inUse.heldBackup(t), sourceLocal)

			if report.OK || !report.copyUnreached() {
				t.Errorf("a folder with only DockBack's own folders in it was taken at its word: %s", report.Summary())
			}
			if after := inUse.heldBackup(t); after.Verified != verifiedOK || after.LastVerifiedAt != 0 {
				t.Errorf("a drive that was not mounted changed the backup: %q, last verified at %d", after.Verified, after.LastVerifiedAt)
			}
		})
	}
}

// The folder holds a file DockBack did not put there, so it is taken at its word
// and the archive is gone from it: a finding, as it always was.
func TestALocalArchiveGoneFromABackupsFolderThatHoldsAFileIsStillAFailedCheck(t *testing.T) {
	inUse := newBackupsFolderInUse(t)
	inUse.passedItsCheck(t)
	inUse.startWithoutTheDrive(t)
	inUse.putAFileIn(t)

	report := inUse.engine.Scrub(context.Background(), inUse.heldBackup(t), sourceLocal)

	if report.OK || report.copyUnreached() {
		t.Fatalf("the test is void: want an archive that is gone from a folder that is there, got %s", report.Summary())
	}
	if gone := inUse.heldBackup(t); gone.Verified != verifiedFailed {
		t.Errorf("its archive is gone, and the backup is still called %q", gone.Verified)
	}
}

func TestWhatABackupIsRefusedFor(t *testing.T) {
	const elsewhereID = "elsewhere"
	type recordedBackup struct {
		copies []Location
		status string
	}
	storedHere := recordedBackup{copies: []Location{localOnly()}}
	sentOn := recordedBackup{copies: healthyOn(elsewhereID)}
	adopted := recordedBackup{copies: healthyOn(elsewhereID)[1:]}
	fromBeforeCopiesWereRecorded := recordedBackup{}
	failed := recordedBackup{status: backupThatFailed}
	running := recordedBackup{status: backupStillRunning}
	emptyFolder := folderThatAnswers{holdsNothing: true}
	oneBackup, twoBackups := fmt.Sprintf(refusedEmptyBackupsFolder, 1), fmt.Sprintf(refusedEmptyBackupsFolder, 2)

	backups := []struct {
		name      string
		folder    storage.Backend
		onRecord  []recordedBackup
		refusedAs string
	}{
		{"a folder that holds something, with a backup stored here", folderThatAnswers{}, []recordedBackup{storedHere}, ""},
		{"a folder that cannot say what it holds, with a backup stored here", folderThatAnswers{cannotSay: errLinkDropped}, []recordedBackup{storedHere}, ""},
		{"a store that is not a folder, with a backup stored here", storeThatAnswers{}, []recordedBackup{storedHere}, ""},
		{"an empty folder, with nothing on record", emptyFolder, nil, ""},
		{"an empty folder, with only a backup adopted from a destination", emptyFolder, []recordedBackup{adopted}, ""},
		{"an empty folder, with only a backup that failed", emptyFolder, []recordedBackup{failed}, ""},
		{"an empty folder, with only a backup still running", emptyFolder, []recordedBackup{running}, ""},
		{"an empty folder, with a backup stored here", emptyFolder, []recordedBackup{storedHere}, oneBackup},
		{"an empty folder, with a backup stored here and sent on", emptyFolder, []recordedBackup{sentOn}, oneBackup},
		{"an empty folder, with a backup from before copies were recorded", emptyFolder, []recordedBackup{fromBeforeCopiesWereRecorded}, oneBackup},
		{"an empty folder, with two stored here, one adopted and one that failed", emptyFolder, []recordedBackup{storedHere, adopted, failed, sentOn}, twoBackups},
	}
	for _, backup := range backups {
		t.Run(backup.name, func(t *testing.T) {
			e, st, _, _ := lockTestEngine(t)
			for index, recorded := range backup.onRecord {
				id := fmt.Sprintf(backupOnRecordID, index)
				addGeneration(t, e, st, drainGeneration{id: id, archiveKey: fmt.Sprintf(archiveOnRecordKey, index), locations: recorded.copies})
				if recorded.status == "" {
					continue
				}
				if err := st.SetBackupStatus(id, recorded.status, ""); err != nil {
					t.Fatal(err)
				}
			}
			e.Storage = backup.folder

			why, refused := e.emptyBackupsFolderRefusal(context.Background())

			if why != backup.refusedAs || refused != (backup.refusedAs != "") {
				t.Errorf("refused %v, saying %q; want %q", refused, why, backup.refusedAs)
			}
		})
	}
}

// With no answer from the catalog there is no telling whether the folder should
// hold anything, and what a backup writes beside a drive hides the drive from
// every check after it.
func TestNoBackupIsWrittenIntoAnEmptyBackupsFolderTheCatalogCannotSpeakFor(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	e.Storage = folderThatAnswers{holdsNothing: true}

	why, refused := e.emptyBackupsFolderRefusal(context.Background())

	if !refused || !strings.Contains(why, saidWhenTheCatalogIsSilent) || !strings.Contains(why, saidOfABackupsFolderWithNoBackups) {
		t.Errorf("refused %v, saying %q", refused, why)
	}
}

// The background sender asks whether the local archive is there before it sends.
// With the backups drive not mounted the answer was "not there", the archive was
// taken for gone, and the copy was given up for good: after that only a deliberate
// send tried it again, drive or no drive.
func TestACopyStillToBeSentIsNotGivenUpWhileTheBackupsDriveIsNotMounted(t *testing.T) {
	inUse := newBackupsFolderInUse(t)
	fastMirrorRetries(t)
	e, st := inUse.engine, inUse.store
	ctx := context.Background()
	destinationDir := inUse.stillToBeSent(t)
	mountAgain := inUse.startWithoutTheDrive(t)

	if ran := e.DrainOffsite(ctx, time.Now()); ran != 1 {
		t.Fatalf("the copy is due: ran %d", ran)
	}

	waiting := copyOn(t, e, st, heldBackupID, folderDestinationID)
	if waiting.GaveUp || !noData(waiting.Status) {
		t.Fatalf("a copy whose archive the drive still holds was given up: %+v", waiting)
	}

	mountAgain()
	afterItsWait := time.Unix(waiting.NextAttemptAt, 0).Add(time.Second)
	if ran := e.DrainOffsite(ctx, afterItsWait); ran != 1 {
		t.Fatalf("the copy is due again: ran %d", ran)
	}
	if sent := copyOn(t, e, st, heldBackupID, folderDestinationID); !sent.Healthy() {
		t.Errorf("with the drive back the copy is sent, got %+v", sent)
	}
	if !onDisk(destinationDir, heldArchiveKey) {
		t.Error("the archive is not on the destination")
	}
}

// The folder holds a file DockBack did not put there, so the archive is gone from
// it, and a copy that needs the archive cannot be sent: given up, as it always was.
func TestACopyStillToBeSentIsGivenUpOnceItsArchiveIsGoneFromAFolderThatHoldsAFile(t *testing.T) {
	inUse := newBackupsFolderInUse(t)
	fastMirrorRetries(t)
	inUse.stillToBeSent(t)
	inUse.startWithoutTheDrive(t)
	inUse.putAFileIn(t)

	if ran := inUse.engine.DrainOffsite(context.Background(), time.Now()); ran != 1 {
		t.Fatalf("the copy is due: ran %d", ran)
	}

	if abandoned := copyOn(t, inUse.engine, inUse.store, heldBackupID, folderDestinationID); !abandoned.GaveUp {
		t.Errorf("a copy whose archive is gone is still being tried: %+v", abandoned)
	}
}

// A send gives a copy up for good only when the local archive it needs is known
// to be gone. No answer is not that, and neither is "not there" from a backups
// folder that stands empty, unless the backup never had a local archive on record.
func TestWhenASendTakesTheLocalArchiveForGone(t *testing.T) {
	const elsewhereID = "elsewhere"
	storedHere := []Location{localOnly()}
	adopted := healthyOn(elsewhereID)[1:]
	var fromBeforeCopiesWereRecorded []Location
	gone, emptyFolder := storeThatAnswers{}, folderThatAnswers{holdsNothing: true}

	sends := []struct {
		name      string
		store     storage.Backend
		onRecord  []Location
		takenGone bool
	}{
		{"the archive is there", storeThatAnswers{there: true}, storedHere, false},
		{"the store gives no answer", storeThatAnswers{noAnswer: errLinkDropped}, storedHere, false},
		{"gone from a folder that holds other things", folderThatAnswers{storeThatAnswers: gone}, storedHere, true},
		{"not in a folder that holds nothing, with the archive on record", emptyFolder, storedHere, false},
		{"not in a folder that cannot say what it holds, with the archive on record", folderThatAnswers{cannotSay: errLinkDropped}, storedHere, false},
		{"not in a folder that holds nothing, for a backup from before copies were recorded", emptyFolder, fromBeforeCopiesWereRecorded, false},
		{"not in a folder that holds nothing, for a backup adopted from a destination", emptyFolder, adopted, true},
		{"gone from a folder that holds other things, for a backup adopted from a destination", folderThatAnswers{storeThatAnswers: gone}, adopted, true},
	}
	for _, send := range sends {
		t.Run(send.name, func(t *testing.T) {
			e, _, _, _ := lockTestEngine(t)
			e.Storage = send.store
			held := &store.Backup{ID: heldBackupID, StorageKey: heldArchiveKey, LocationsJSON: mustJSON(send.onRecord)}

			if taken := e.localArchiveGone(context.Background(), held); taken != send.takenGone {
				t.Errorf("taken for gone: %v, want %v", taken, send.takenGone)
			}
		})
	}
}
