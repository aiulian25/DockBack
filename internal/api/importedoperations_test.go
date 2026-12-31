package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"dockback/internal/store"
)

const (
	importedBackupID   = "queued-when-the-backup-was-taken"
	importedHoldRow    = "op:web-id"
	heldBackupsPath    = "/api/backups/queue/held/"
	importedAlertsRead = 20
)

// fleetOnARestoredCatalog is a fleet whose catalog an application restore has
// just put in place. The backup it came from held one queued backup of the web
// container and one record of that container being paused; both had been
// settled on the live catalog since.
func fleetOnARestoredCatalog(t *testing.T) *scheduleFleet {
	t.Helper()
	options, err := json.Marshal(byHandOf(webContainer))
	if err != nil {
		t.Fatal(err)
	}
	queuedAndHeld := func(catalog *store.Store) error {
		job := store.QueuedJobRow{ID: importedBackupID, NodeID: scheduleNodeOne, NodeName: "node-" + scheduleNodeOne, OptsJSON: string(options), Seq: 1}
		if err := catalog.SaveQueuedJob(job); err != nil {
			return err
		}
		return catalog.AddWorkloadHold(store.WorkloadHold{
			ID: importedHoldRow, NodeID: scheduleNodeOne, ContainerID: webContainer.id, OpID: "op", Name: webContainer.name,
			Kind: "pause", State: "acquired", CreatedAt: 1,
		})
	}
	settledSince := func(catalog *store.Store) error {
		if err := catalog.DeleteQueuedJob(importedBackupID); err != nil {
			return err
		}
		return catalog.DeleteWorkloadHold(importedHoldRow)
	}
	restored, err := store.TestOnlyRestoredCatalog(t.TempDir(), queuedAndHeld, settledSince)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { restored.Close() })
	fleet := &scheduleFleet{t: t, store: restored, nodes: map[string]*scheduleNode{}}
	fleet.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	return fleet
}

// startAfterTheRestore is the start that follows an application restore, as
// far as the queue and the journal go.
func startAfterTheRestore(t *testing.T, fleet *scheduleFleet) *Server {
	t.Helper()
	s := fleet.start()
	knowsItsContainers(s, scheduleNodeOne, webContainer)
	s.holdImportedOperations()
	s.resumeQueueOfTheLastProcess()
	return s
}

func listHeld(t *testing.T, s *Server) []WaitingBackup {
	t.Helper()
	var answer waitingBackupsAnswer
	if err := json.Unmarshal([]byte(waitingListBody(t, s)), &answer); err != nil {
		t.Fatal(err)
	}
	return answer.Held
}

func heldBackupRequest(s *Server, method, id string, handle http.HandlerFunc) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, heldBackupsPath+id, nil)
	request.SetPathValue("id", id)
	recorder := httptest.NewRecorder()
	handle(recorder, request)
	return recorder
}

func importedAlerts(t *testing.T, s *Server) []string {
	t.Helper()
	s.outbound.Wait()
	alerts, err := s.store.ListAlerts(false, importedAlertsRead, 0)
	if err != nil {
		t.Fatal(err)
	}
	var titles []string
	for _, alert := range alerts {
		titles = append(titles, alert.Title)
	}
	return titles
}

// CAT-B: the start after an application restore resumed the backup that was
// queued when the restored backup was taken, although it had run since.
func TestABackupQueuedInARestoredApplicationBackupIsHeldAndNotStarted(t *testing.T) {
	s := startAfterTheRestore(t, fleetOnARestoredCatalog(t))

	if waiting := listWaiting(t, s); len(waiting) != 0 {
		t.Errorf("the restored queue was resumed: %v", idsOf(waiting))
	}
	held := listHeld(t, s)
	if len(held) != 1 || held[0].ID != importedBackupID || held[0].Target != webContainer.name || held[0].NodeID != scheduleNodeOne {
		t.Fatalf("held for review: %+v", held)
	}
	hold, err := s.store.GetWorkloadHold(importedHoldRow)
	if err != nil || !hold.NeedsOperator || hold.Outcome != store.ImportedHoldOutcome {
		t.Errorf("the restored hold record is %+v (%v): it must wait for somebody", hold, err)
	}
	titles := importedAlerts(t, s)
	if len(titles) != 1 || titles[0] != importedOperationsTitle {
		t.Errorf("alerts raised: %v", titles)
	}
}

func TestAHeldBackupStartsWhenSomebodyAsksAndOnlyOnce(t *testing.T) {
	s := startAfterTheRestore(t, fleetOnARestoredCatalog(t))

	answer := heldBackupRequest(s, http.MethodPost, importedBackupID, s.handleRunHeldBackup)

	if answer.Code != http.StatusOK {
		t.Fatalf("the run was answered %d: %s", answer.Code, answer.Body.String())
	}
	if waiting := onlyWaiting(t, s); waiting.ID != importedBackupID || waiting.Target != webContainer.name {
		t.Errorf("it is waiting as %+v", waiting)
	}
	if held := listHeld(t, s); len(held) != 0 {
		t.Errorf("it is still listed as held: %+v", held)
	}
	if again := heldBackupRequest(s, http.MethodPost, importedBackupID, s.handleRunHeldBackup); again.Code != http.StatusNotFound {
		t.Errorf("a second run was answered %d", again.Code)
	}
	if queued := len(listWaiting(t, s)); queued != 1 {
		t.Errorf("the queue holds %d backups after two requests for one", queued)
	}
}

func TestAHeldBackupThatIsDismissedNeverRuns(t *testing.T) {
	s := startAfterTheRestore(t, fleetOnARestoredCatalog(t))

	answer := heldBackupRequest(s, http.MethodDelete, importedBackupID, s.handleDismissHeldBackup)

	if answer.Code != http.StatusOK {
		t.Fatalf("the dismissal was answered %d: %s", answer.Code, answer.Body.String())
	}
	if len(listWaiting(t, s)) != 0 || len(listHeld(t, s)) != 0 {
		t.Errorf("it is still listed: waiting %v, held %v", listWaiting(t, s), listHeld(t, s))
	}
	if again := heldBackupRequest(s, http.MethodPost, importedBackupID, s.handleRunHeldBackup); again.Code != http.StatusNotFound {
		t.Errorf("a run of the dismissed backup was answered %d", again.Code)
	}
	if again := heldBackupRequest(s, http.MethodDelete, importedBackupID, s.handleDismissHeldBackup); again.Code != http.StatusNotFound {
		t.Errorf("a second dismissal was answered %d", again.Code)
	}
}

// Held work stays held across later restarts, and what is queued after the
// restore is ordinary work.
func TestALaterRestartKeepsWhatIsHeldAndResumesWhatWasQueuedSince(t *testing.T) {
	fleet := fleetOnARestoredCatalog(t)
	first := startAfterTheRestore(t, fleet)
	queuedSince := first.enqueueBackup("node-"+scheduleNodeOne, byHandOf(webContainer), 0)

	second := startAfterTheRestore(t, fleet)

	if waiting := onlyWaiting(t, second); waiting.ID != queuedSince {
		t.Errorf("the restart resumed %+v, not the backup queued since the restore", waiting)
	}
	if held := listHeld(t, second); len(held) != 1 || held[0].ID != importedBackupID {
		t.Errorf("held after the restart: %+v", held)
	}
	if titles := importedAlerts(t, second); len(titles) != 1 {
		t.Errorf("the alert was raised again on a later restart: %v", titles)
	}
}

// The control: a restart with no restore before it resumes its queue, holds
// nothing and says nothing.
func TestAnOrdinaryRestartResumesItsQueueAsBefore(t *testing.T) {
	fleet := newScheduleFleet(t)
	fleet.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	crashed := fleet.start()
	queued := crashed.enqueueBackup("node-"+scheduleNodeOne, byHandOf(webContainer), 0)

	restarted := startAfterTheRestore(t, fleet)

	if waiting := onlyWaiting(t, restarted); waiting.ID != queued {
		t.Errorf("the restart resumed %+v", waiting)
	}
	if held := listHeld(t, restarted); len(held) != 0 {
		t.Errorf("an ordinary restart held %+v", held)
	}
	if titles := importedAlerts(t, restarted); len(titles) != 0 {
		t.Errorf("an ordinary restart raised %v", titles)
	}
}

func TestHeldBackupsAreChangedWithTheSessionsTokenOnly(t *testing.T) {
	s := startAfterTheRestore(t, fleetOnARestoredCatalog(t))
	withASession(t, s)
	handler := s.Handler(fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<!doctype html>")}})
	ask := func(method, token string) int {
		request := httptest.NewRequest(method, heldBackupsPath+importedBackupID+strings.Repeat("/run", runSuffixFor(method)), nil)
		request.AddCookie(&http.Cookie{Name: sessionCookie, Value: waitingListSession})
		if token != "" {
			request.Header.Set("X-CSRF-Token", token)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Code
	}

	if code := ask(http.MethodPost, ""); code != http.StatusForbidden {
		t.Errorf("a run without the session's token was answered %d", code)
	}
	if code := ask(http.MethodDelete, tokenOfAnotherSession); code != http.StatusForbidden {
		t.Errorf("a dismissal with another session's token was answered %d", code)
	}
	if held := listHeld(t, s); len(held) != 1 {
		t.Fatalf("a refused request changed the held list: %+v", held)
	}
	if code := ask(http.MethodPost, waitingListCSRFToken); code != http.StatusOK {
		t.Errorf("a run with the session's token was answered %d", code)
	}
}

// runSuffixFor is one for the method that takes the /run path and none for the
// one that takes the bare path.
func runSuffixFor(method string) int {
	if method == http.MethodPost {
		return 1
	}
	return 0
}
