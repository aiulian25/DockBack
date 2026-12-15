package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dockback/internal/backup"
	"dockback/internal/crypto"
	"dockback/internal/notify"
	"dockback/internal/storage"
	"dockback/internal/store"
)

// locs builds a LocationsJSON string.
func locsJSON(ls ...backup.Location) string { b, _ := json.Marshal(ls); return string(b) }

func healthyDest(id string) backup.Location {
	return backup.Location{Kind: "dest", DestID: id, Name: id, Type: "smb"}
}
func failedDest(id string) backup.Location {
	return backup.Location{Kind: "dest", DestID: id, Name: id, Type: "smb", Status: "failed"}
}
func localLoc() backup.Location { return backup.Location{Kind: "local", Name: "local", Type: "local"} }

func TestBackfillCandidates(t *testing.T) {
	all := []*store.Backup{
		// Node n1's policy includes d1.
		{ID: "b1", NodeID: "n1", Status: "success", CreatedAt: 300, LocationsJSON: locsJSON(localLoc())},                    // no copy → candidate
		{ID: "b2", NodeID: "n1", Status: "success", CreatedAt: 100, LocationsJSON: locsJSON(localLoc(), healthyDest("d1"))}, // healthy copy → excluded
		{ID: "b3", NodeID: "n1", Status: "success", CreatedAt: 200, LocationsJSON: locsJSON(localLoc(), failedDest("d1"))},  // failed copy → re-attempt
		{ID: "bf", NodeID: "n1", Status: "failed", CreatedAt: 50, LocationsJSON: locsJSON(localLoc())},                      // not success → skip
		// Node n2's policy EXCLUDES d1 → its backups are skipped even with no copy.
		{ID: "b4", NodeID: "n2", Status: "success", CreatedAt: 10, LocationsJSON: locsJSON(localLoc())},
	}
	eff := func(nodeID string) []string {
		if nodeID == "n1" {
			return []string{"d1", "d2"}
		}
		return []string{"d2"} // n2 excludes d1
	}

	got := backfillCandidates(all, "d1", eff)
	// Expect b3 (created 200) then b1 (created 300) — oldest-first; b2 excluded
	// (healthy), bf excluded (failed status), b4 excluded (policy).
	if len(got) != 2 {
		t.Fatalf("want 2 candidates, got %d: %+v", len(got), got)
	}
	if got[0].ID != "b3" || got[1].ID != "b1" {
		t.Fatalf("want oldest-first [b3,b1], got [%s,%s]", got[0].ID, got[1].ID)
	}
}

func TestBackfillCandidatesNoneWhenAllCovered(t *testing.T) {
	all := []*store.Backup{
		{ID: "b1", NodeID: "n1", Status: "success", CreatedAt: 1, LocationsJSON: locsJSON(healthyDest("d1"))},
	}
	eff := func(string) []string { return []string{"d1"} }
	if got := backfillCandidates(all, "d1", eff); len(got) != 0 {
		t.Fatalf("all covered → want 0, got %d", len(got))
	}
}

// A finished copy stops being one to count on when a check finds fault with it
// (DBC-007). Backfill sends that backup again, and leaves alone a copy that passed
// its check or has not had one yet.
func TestBackfillSendsAgainACopyThatFailedItsCheck(t *testing.T) {
	failedCheck, passedCheck := false, true
	rotten, verified := healthyDest("d1"), healthyDest("d1")
	rotten.VerifyOK, verified.VerifyOK = &failedCheck, &passedCheck
	all := []*store.Backup{
		{ID: "rotten", NodeID: "n1", Status: "success", CreatedAt: 1, LocationsJSON: locsJSON(localLoc(), rotten)},
		{ID: "verified", NodeID: "n1", Status: "success", CreatedAt: 2, LocationsJSON: locsJSON(localLoc(), verified)},
		{ID: "unchecked", NodeID: "n1", Status: "success", CreatedAt: 3, LocationsJSON: locsJSON(localLoc(), healthyDest("d1"))},
	}
	everywhere := func(string) []string { return []string{"d1"} }

	got := backfillCandidates(all, "d1", everywhere)

	if len(got) != 1 || got[0].ID != "rotten" {
		t.Fatalf("only the copy that failed its check is sent again, got %d: %+v", len(got), got)
	}
}

// DBC-008: what a backfill reports is what its sends did. These run the handler
// against a temporary catalog, a temporary local store and a directory standing in
// for the destination, and read the result the way a client does.

const (
	backfillNodeID  = "n1"
	backfillDestID  = "d1"
	backfillWrapped = "wrapped-key-of-this-backup"
	// backfillManifestSidecar is the first file of a copy's recovery envelope.
	backfillManifestSidecar = ".manifest.json"
	backfillQueueLog        = "ops:queue"
	backfillDoneAction      = "destination.backfill.done"
	backfillPollEvery       = 10 * time.Millisecond
	backfillDeadline        = 2 * time.Minute
)

// backfillReport is the status endpoint's answer as a client reads it.
type backfillReport struct {
	Total          int  `json:"total"`
	Done           int  `json:"done"`
	Failed         int  `json:"failed"`
	Deferred       int  `json:"deferred"`
	AlreadyHealthy int  `json:"already_healthy"`
	Refused        int  `json:"refused"`
	Running        bool `json:"running"`
}

type backfillFixture struct {
	server  *Server
	local   storage.Backend
	destDir string
}

// newBackfillFixture is a server with one node whose policy sends to one local
// destination. arrange may change that destination before it is saved.
func newBackfillFixture(t *testing.T, arrange func(destination *store.Destination, settings map[string]string)) *backfillFixture {
	t.Helper()
	st := testStore(t)
	local, err := storage.NewLocal(filepath.Join(t.TempDir(), "local"))
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	fixture := &backfillFixture{local: local, destDir: filepath.Join(t.TempDir(), "destination")}
	fixture.server = &Server{
		store:    st,
		bcast:    newBroadcaster(16),
		engine:   &backup.Engine{Store: st, Storage: local, Key: key, Log: func(string, string, string) {}},
		notifier: notify.New(func() (notify.Config, error) { return notify.Config{}, nil }, func(string, string) {}),
	}
	if err := st.UpsertNode(&store.Node{ID: backfillNodeID, Name: "node", Transport: "local", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(policyDestinationsKey, `["`+backfillDestID+`"]`); err != nil {
		t.Fatal(err)
	}
	destination := &store.Destination{ID: backfillDestID, Name: "offsite", Type: "local", Enabled: true}
	settings := map[string]string{"path": fixture.destDir, "seal_manifests": "false"}
	if arrange != nil {
		arrange(destination, settings)
	}
	settingsJSON, _ := json.Marshal(settings)
	if destination.ConfigEnc, err = crypto.SealString(string(settingsJSON), key); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateDestination(destination); err != nil {
		t.Fatal(err)
	}
	return fixture
}

// outsideItsWindow gives a destination an upload window that cannot include now.
func outsideItsWindow(_ *store.Destination, settings map[string]string) {
	now := time.Now()
	settings["upload_window_start"] = now.Add(2 * time.Hour).Format("15:04")
	settings["upload_window_end"] = now.Add(3 * time.Hour).Format("15:04")
}

func backfillArchiveKey(backupID string) string {
	return backfillNodeID + "/web/2026-01-01_00-00-00_" + backupID + ".dback"
}

// addBackup stores a finished backup that has only its local copy.
func (f *backfillFixture) addBackup(t *testing.T, id, parent string, createdAt int64) {
	t.Helper()
	if _, err := f.local.Put(context.Background(), backfillArchiveKey(id), strings.NewReader("ciphertext of "+id)); err != nil {
		t.Fatal(err)
	}
	manifest, _ := json.Marshal(backup.Manifest{BackupID: id, NodeID: backfillNodeID, TargetName: id, Parent: parent, Incremental: parent != "", WrappedKey: backfillWrapped})
	b := &store.Backup{ID: id, NodeID: backfillNodeID, TargetName: id, Status: "success", StorageKey: backfillArchiveKey(id),
		ManifestJSON: string(manifest), LocationsJSON: locsJSON(localLoc()), CreatedAt: createdAt}
	if err := f.server.store.CreateBackup(b); err != nil {
		t.Fatal(err)
	}
	if err := f.server.store.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}
}

// run starts a backfill through the handler, waits for it, and returns what the
// status endpoint then says.
func (f *backfillFixture) run(t *testing.T) backfillReport {
	t.Helper()
	path := "/api/destinations/" + backfillDestID + "/backfill"
	start := httptest.NewRequest(http.MethodPost, path, nil)
	start.SetPathValue("id", backfillDestID)
	started := httptest.NewRecorder()
	f.server.handleBackfillDestination(started, start)
	if started.Code != http.StatusAccepted {
		t.Fatalf("the backfill did not start: %d %s", started.Code, started.Body.String())
	}
	deadline := time.Now().Add(backfillDeadline)
	for f.server.backfillGet(backfillDestID).Running {
		if time.Now().After(deadline) {
			t.Fatal("the backfill did not finish")
		}
		time.Sleep(backfillPollEvery)
	}
	status := httptest.NewRequest(http.MethodGet, path, nil)
	status.SetPathValue("id", backfillDestID)
	answered := httptest.NewRecorder()
	f.server.handleBackfillStatus(answered, status)
	var report backfillReport
	if err := json.Unmarshal(answered.Body.Bytes(), &report); err != nil {
		t.Fatalf("status is not JSON: %v: %s", err, answered.Body.String())
	}
	return report
}

func (f *backfillFixture) onDestination(key string) bool {
	_, err := os.Stat(filepath.Join(f.destDir, key))
	return err == nil
}

// copyOnDestination is what the catalog says of a backup's copy on the destination.
func (f *backfillFixture) copyOnDestination(t *testing.T, backupID string) backup.Location {
	t.Helper()
	b, err := f.server.store.GetBackup(backupID)
	if err != nil {
		t.Fatal(err)
	}
	var copies []backup.Location
	if err := json.Unmarshal([]byte(b.LocationsJSON), &copies); err != nil {
		t.Fatal(err)
	}
	for _, l := range copies {
		if l.DestID == backfillDestID {
			return l
		}
	}
	t.Fatalf("%s has no record for the destination: %s", backupID, b.LocationsJSON)
	return backup.Location{}
}

// auditOfTheRun is the detail the finished backfill left in the audit trail.
func (f *backfillFixture) auditOfTheRun(t *testing.T) string {
	t.Helper()
	entries, err := f.server.store.ListAudit(20)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Action == backfillDoneAction {
			return entry.Detail
		}
	}
	t.Fatal("the finished backfill left no audit record")
	return ""
}

// lastQueueLine is the last thing the backfill wrote to the queue log.
func (f *backfillFixture) lastQueueLine(t *testing.T) string {
	t.Helper()
	lines, err := f.server.store.GetRunLog(backfillQueueLog)
	if err != nil || len(lines) == 0 {
		t.Fatalf("the backfill wrote nothing to the queue log: %v", err)
	}
	return lines[len(lines)-1].Msg
}

func mustSay(t *testing.T, what, text string, phrases ...string) {
	t.Helper()
	for _, phrase := range phrases {
		if !strings.Contains(text, phrase) {
			t.Errorf("%s must say %q: %q", what, phrase, text)
		}
	}
}

// The normal path: every copy arrives with its envelope, and every one is counted.
func TestBackfillCountsFinishedCopiesAsMirrored(t *testing.T) {
	f := newBackfillFixture(t, nil)
	f.addBackup(t, "first", "", 1)
	f.addBackup(t, "second", "", 2)

	got := f.run(t)

	want := backfillReport{Total: 2, Done: 2}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for _, id := range []string{"first", "second"} {
		if !f.onDestination(backfillArchiveKey(id)) || !f.onDestination(backfillArchiveKey(id)+backfillManifestSidecar) {
			t.Errorf("%s must be on the destination with its envelope", id)
		}
	}
	mustSay(t, "the audit record", f.auditOfTheRun(t), "done=2", "failed=0", "total=2")
	mustSay(t, "the queue log", f.lastQueueLine(t), "2 mirrored")
	if alerts := alertsOfKind(t, f.server, notify.KindNoOffsite); len(alerts) != 0 {
		t.Errorf("a backfill that sent everything raises no alert: %+v", alerts)
	}
}

// The finding: outside the upload window nothing is sent, and every candidate was
// counted as mirrored.
func TestBackfillOutsideTheWindowCountsDeferredCopiesAsDeferred(t *testing.T) {
	f := newBackfillFixture(t, outsideItsWindow)
	f.addBackup(t, "first", "", 1)
	f.addBackup(t, "second", "", 2)

	got := f.run(t)

	want := backfillReport{Total: 2, Deferred: 2}
	if got != want {
		t.Fatalf("nothing was sent, so nothing is mirrored: got %+v, want %+v", got, want)
	}
	if f.onDestination(backfillArchiveKey("first")) {
		t.Error("a deferred copy must not be on the destination")
	}
	if l := f.copyOnDestination(t, "first"); l.Status != "deferred" {
		t.Errorf("the copy stays deferred for the drain to send: %+v", l)
	}
	mustSay(t, "the audit record", f.auditOfTheRun(t), "done=0", "deferred=2", "total=2")
	mustSay(t, "the queue log", f.lastQueueLine(t), "0 mirrored", "2 deferred")
	if alerts := alertsOfKind(t, f.server, notify.KindNoOffsite); len(alerts) != 0 {
		t.Errorf("a copy waiting for its window is not a failure to report: %+v", alerts)
	}
}

// A copy that was sound by the time its turn came is neither mirrored by this run
// nor failed. Here the delta is older on the clock than the backup it is built on,
// so sending it takes that backup to the destination first.
func TestBackfillCountsACopyAlreadyThereAsAlreadyThere(t *testing.T) {
	f := newBackfillFixture(t, nil)
	f.addBackup(t, "delta", "baseline", 1)
	f.addBackup(t, "baseline", "", 2)

	got := f.run(t)

	want := backfillReport{Total: 2, Done: 1, AlreadyHealthy: 1}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for _, id := range []string{"delta", "baseline"} {
		if l := f.copyOnDestination(t, id); l.Status != "" {
			t.Errorf("%s must have a finished copy: %+v", id, l)
		}
	}
	if alerts := alertsOfKind(t, f.server, notify.KindNoOffsite); len(alerts) != 0 {
		t.Errorf("a copy that is already there is not a failure to report: %+v", alerts)
	}
}

// A disabled destination is sent nothing. That used to read as every backup
// failing because "all enabled destinations already have a copy".
func TestBackfillOfADisabledDestinationCountsEveryCopyAsNotSent(t *testing.T) {
	f := newBackfillFixture(t, func(destination *store.Destination, _ map[string]string) { destination.Enabled = false })
	f.addBackup(t, "first", "", 1)

	got := f.run(t)

	want := backfillReport{Total: 1, Refused: 1}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if f.onDestination(backfillArchiveKey("first")) {
		t.Error("nothing is sent to a disabled destination")
	}
	mustSay(t, "the audit record", f.auditOfTheRun(t), "done=0", "refused=1")
	mustSay(t, "the queue log", f.lastQueueLine(t), "0 mirrored", "1 not sent")
}

// A delta whose parent is gone from the catalog is held back until someone acts
// (DBC-007). It is not waiting for anything, so it is not counted as deferred.
func TestBackfillCountsACopyOnlySomeoneCanUnblockAsNotSent(t *testing.T) {
	f := newBackfillFixture(t, nil)
	f.addBackup(t, "orphan", "gone", 1)

	got := f.run(t)

	want := backfillReport{Total: 1, Refused: 1}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if alerts := alertsOfKind(t, f.server, notify.KindNoOffsite); len(alerts) != 1 {
		t.Errorf("a copy that needs someone is reported: %+v", alerts)
	}
}
