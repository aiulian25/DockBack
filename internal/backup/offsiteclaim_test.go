package backup

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dockback/internal/crypto"
	"dockback/internal/notify"
	"dockback/internal/storage"
	"dockback/internal/store"
)

// A notice about a new backup may say "verified" only once the catalog holds
// that verdict. These run the real storage tail (pack, mirror, publish, verify)
// and record, for every notice and log line, what the catalog said at the moment
// it went out.

const (
	claimBackupID = "bk-claim"
	claimNode     = "node1"
	claimTarget   = "app"
)

type said struct {
	kind, title, message string
	// catalogVerdict is the backup's verification in the catalog when this was
	// said: "" while nothing has been recorded.
	catalogVerdict string
	// published is whether the catalog listed the backup as stored.
	published bool
}

type claimRun struct {
	engine  *Engine
	store   *store.Store
	path    string
	notices []said
	lines   []said
}

func (run *claimRun) catalogNow() (verdict string, published bool) {
	row, err := run.store.GetBackup(claimBackupID)
	if err != nil {
		return "", false
	}
	return row.Verified, row.Status == "success"
}

func newClaimRun(t *testing.T) *claimRun {
	t.Helper()
	run := &claimRun{path: filepath.Join(t.TempDir(), "catalog.db")}
	catalog, err := store.Open(run.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { catalog.Close() })
	local, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	for index := range key {
		key[index] = byte(index + 3)
	}
	run.store = catalog
	run.engine = &Engine{Store: catalog, Storage: local, Key: key}
	run.engine.Notify = func(kind, title, message string) {
		verdict, published := run.catalogNow()
		run.notices = append(run.notices, said{kind, title, message, verdict, published})
	}
	run.engine.Log = func(_, level, message string) {
		verdict, published := run.catalogNow()
		run.lines = append(run.lines, said{level, "", message, verdict, published})
	}
	return run
}

// destination adds an offsite destination. config "" makes one whose settings
// cannot be opened, so every upload to it fails.
func (run *claimRun) destination(t *testing.T, id string, config map[string]string) {
	t.Helper()
	sealed := []byte("not a sealed configuration")
	if config != nil {
		var err error
		sealed, err = crypto.SealString(mustJSON(config), run.engine.Key)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := run.store.CreateDestination(&store.Destination{ID: id, Name: id, Type: "local", Enabled: true, ConfigEnc: sealed}); err != nil {
		t.Fatal(err)
	}
}

// closedUploadWindow is an upload window that is never open at the time a test
// runs: it starts an hour from now and lasts a minute.
func closedUploadWindow(dir string) map[string]string {
	opens := time.Now().Add(time.Hour)
	return map[string]string{
		"path":                dir,
		"upload_window_start": opens.Format("15:04"),
		"upload_window_end":   opens.Add(time.Minute).Format("15:04"),
	}
}

// storeOneBackup runs the shared tail for one small capture.
func (run *claimRun) storeOneBackup(t *testing.T, ctx context.Context) error {
	t.Helper()
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "volumes.tar"), []byte("captured data"), 0o600); err != nil {
		t.Fatal(err)
	}
	row := &store.Backup{ID: claimBackupID, NodeID: claimNode, TargetName: claimTarget, Status: "running", CreatedAt: time.Now().Unix()}
	if err := run.store.CreateBackup(row); err != nil {
		t.Fatal(err)
	}
	manifest := &Manifest{BackupID: claimBackupID, NodeID: claimNode, TargetName: claimTarget}
	algo, level, window, _ := parseCompression("balanced")
	_, err := run.engine.storeAndVerify(ctx, claimBackupID, claimNode, "", claimTarget, row, &manifest, Options{NodeID: claimNode}, work, algo, level, window, 0, time.Now())
	return err
}

func claimsVerified(text string) bool {
	lowered := strings.ToLower(text)
	return strings.Contains(lowered, "verified") && !strings.Contains(lowered, "unverified") && !strings.Contains(lowered, "verified next")
}

// noClaimBeforeItsEvidence fails if anything said the backup was verified while
// the catalog did not hold a passing verdict.
func (run *claimRun) noClaimBeforeItsEvidence(t *testing.T) {
	t.Helper()
	for _, spoken := range append(append([]said{}, run.notices...), run.lines...) {
		if claimsVerified(spoken.title+" "+spoken.message) && spoken.catalogVerdict != verifiedOK {
			t.Errorf("said %q while the catalog held verdict %q", spoken.title+" "+spoken.message, spoken.catalogVerdict)
		}
	}
}

func (run *claimRun) noticesOf(kind string) []said {
	var found []said
	for _, notice := range run.notices {
		if notice.kind == kind {
			found = append(found, notice)
		}
	}
	return found
}

func TestAFailedOffsiteCopyIsAnnouncedAfterTheVerdictIsSaved(t *testing.T) {
	run := newClaimRun(t)
	run.destination(t, "broken", nil)

	if err := run.storeOneBackup(t, context.Background()); err != nil {
		t.Fatal(err)
	}

	shortfall := run.noticesOf(notify.KindNoOffsite)
	if len(shortfall) != 1 {
		t.Fatalf("want one offsite notice, got %+v", run.notices)
	}
	if shortfall[0].catalogVerdict != verifiedOK || !shortfall[0].published {
		t.Fatalf("the offsite notice went out while the catalog held verdict %q, published=%v", shortfall[0].catalogVerdict, shortfall[0].published)
	}
	if !strings.Contains(shortfall[0].message, "verified locally") {
		t.Fatalf("a saved passing verdict should be reported: %q", shortfall[0].message)
	}
	run.noClaimBeforeItsEvidence(t)
}

func TestADeferredOffsiteCopyClaimsNothingBeforeTheVerdict(t *testing.T) {
	run := newClaimRun(t)
	run.destination(t, "later", closedUploadWindow(t.TempDir()))

	if err := run.storeOneBackup(t, context.Background()); err != nil {
		t.Fatal(err)
	}

	if len(run.noticesOf(notify.KindNoOffsite)) != 0 {
		t.Fatalf("a deferred upload is not a failed one: %+v", run.notices)
	}
	deferredSaid := false
	for _, line := range run.lines {
		deferredSaid = deferredSaid || strings.Contains(line.message, "deferred to their upload window")
	}
	if !deferredSaid {
		t.Fatal("the fixture did not defer its upload")
	}
	run.noClaimBeforeItsEvidence(t)
}

// The run is cancelled once its uploads have failed. It is never published, so
// nobody is told anything about a backup that does not exist.
func TestACancelledRunSendsNoOffsiteNotice(t *testing.T) {
	run := newClaimRun(t)
	run.destination(t, "broken", nil)
	ctx, cancel := context.WithCancel(context.Background())
	reportLines := run.engine.Log
	run.engine.Log = func(id, level, message string) {
		reportLines(id, level, message)
		if strings.Contains(message, "DEGRADED offsite copies") {
			cancel()
		}
	}

	err := run.storeOneBackup(t, ctx)

	if err == nil {
		t.Fatal("the fixture should have cancelled the run")
	}
	if len(run.notices) != 0 {
		t.Fatalf("a cancelled run announced: %+v", run.notices)
	}
	if _, published := run.catalogNow(); published {
		t.Fatal("a cancelled run was published")
	}
	run.noClaimBeforeItsEvidence(t)
}

// The archive cannot be read back: the verdict is a failure, and the offsite
// notice must not call the local copy verified.
func TestAnOffsiteNoticeForABackupThatFailedVerificationSaysSo(t *testing.T) {
	run := newClaimRun(t)
	run.destination(t, "broken", nil)
	run.engine.Storage = unreadableAfterStoring{Backend: run.engine.Storage}

	if err := run.storeOneBackup(t, context.Background()); err != nil {
		t.Fatal(err)
	}

	if len(run.noticesOf(notify.KindVerifyFailed)) != 1 {
		t.Fatalf("the failed verification was not announced: %+v", run.notices)
	}
	shortfall := run.noticesOf(notify.KindNoOffsite)
	if len(shortfall) != 1 || !strings.Contains(shortfall[0].message, "did NOT pass verification") {
		t.Fatalf("the offsite notice for a rejected backup: %+v", shortfall)
	}
	run.noClaimBeforeItsEvidence(t)
}

// unreadableAfterStoring stores archives and refuses to hand them back.
type unreadableAfterStoring struct{ storage.Backend }

func (unreadableAfterStoring) Get(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("read refused")
}

// The verification passes and the catalog refuses the verdict. The backup stays
// listed as unverified, and nothing says otherwise.
func TestAVerdictThatCouldNotBeSavedIsNotAnnouncedAsVerified(t *testing.T) {
	run := newClaimRun(t)
	run.destination(t, "broken", nil)
	second, err := sql.Open("sqlite", run.path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if _, err := second.Exec(`CREATE TRIGGER refuse_verdict BEFORE UPDATE OF verified ON backups WHEN NEW.verified <> OLD.verified BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}

	if err := run.storeOneBackup(t, context.Background()); err != nil {
		t.Fatal(err)
	}

	if verdict, _ := run.catalogNow(); verdict == verifiedOK {
		t.Fatal("the fixture should have refused the verdict")
	}
	if len(run.noticesOf(notify.KindBackupSuccess)) != 0 {
		t.Fatalf("a verdict that was not saved was announced as verified: %+v", run.notices)
	}
	shortfall := run.noticesOf(notify.KindNoOffsite)
	if len(shortfall) != 1 || !strings.Contains(shortfall[0].message, "listed as unverified") {
		t.Fatalf("the offsite notice for an unsaved verdict: %+v", shortfall)
	}
	run.noClaimBeforeItsEvidence(t)
}

func TestAHealthyBackupIsAnnouncedVerifiedOnceAndOnlyAfterTheVerdict(t *testing.T) {
	run := newClaimRun(t)
	run.destination(t, "offsite", map[string]string{"path": t.TempDir()})

	if err := run.storeOneBackup(t, context.Background()); err != nil {
		t.Fatal(err)
	}

	if len(run.noticesOf(notify.KindNoOffsite)) != 0 {
		t.Fatalf("a healthy backup raised an offsite notice: %+v", run.notices)
	}
	verified := run.noticesOf(notify.KindBackupSuccess)
	if len(verified) != 1 || verified[0].catalogVerdict != verifiedOK {
		t.Fatalf("want one verified notice sent after the verdict was saved, got %+v", verified)
	}
	run.noClaimBeforeItsEvidence(t)
}

func TestTheOffsiteNoticeMatchesTheLocalVerdict(t *testing.T) {
	cases := map[localVerdict]string{
		localVerified:   "backed up and verified locally",
		localRejected:   "did NOT pass verification",
		localUnrecorded: "listed as unverified",
	}
	for verdict, want := range cases {
		message := offsiteShortfallMessage(claimTarget, claimNode, 2, verdict)
		if !strings.Contains(message, want) || !strings.Contains(message, "2 offsite destination(s) failed") {
			t.Errorf("verdict %d: %q", verdict, message)
		}
	}
}
