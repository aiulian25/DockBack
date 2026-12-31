package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"dockback/internal/backup"
	"dockback/internal/crypto"
	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// ---------------------------------------------------------------------------
// SO-5, the list: GET /api/backups/queue names every backup the dispatcher has
// not started. They drive the queue on the fleet of schedule_test.go, the way
// stillwaiting_test.go does.
// ---------------------------------------------------------------------------

const (
	waitingBackupsPath   = "/api/backups/queue"
	emptyWaitingList     = `{"waiting":[],"held":[]}`
	volumeBackedUpAlone  = "pgdata"
	secondAttempt        = 2
	shortBackupIDLength  = 8
	waitingListSession   = "waiting-list-session"
	waitingListPassword  = "a-password-for-the-waiting-list"
	waitingListUser      = "admin"
	clockSecondsOfSlack  = 1
	heldByTheOptionsOnly = "held-by-the-options-only"

	waitingListCSRFToken  = "the-token-the-session-was-given"
	tokenOfAnotherSession = "the-token-of-another-session"
	auditedAsWaiting      = ", waiting to start"
	auditedCancelAction   = "backup.cancel"
	runningBackupID       = "a-backup-that-is-running"
	backupNobodyHas       = "a-backup-nobody-has"
	cancelRefusedSaying   = "no queued or running backup with that id"
)

// The fields a waiting backup is listed with. Its options are not among them.
var waitingBackupFields = []string{
	"attempt", "id", "node_id", "node_name", "not_before", "queued_at", "schedule_id", "schedule_name", "target",
}

// Whether a token of each scope may read the list: the scopes that read the fleet's
// backups may, and the ones for the dashboard's widget and for the metrics may not.
var scopesAndWhetherTheyReadTheList = map[string]bool{"read": true, "backup": true, "widget": false, "metrics": false}

// knowsItsContainers fills the inventory cache the way a refresh of the node does:
// it is where a waiting backup's container gets its name from.
func knowsItsContainers(s *Server, nodeID string, containers ...listedContainer) {
	known := make([]*dockercli.Container, 0, len(containers))
	for _, container := range containers {
		known = append(known, &dockercli.Container{ID: container.id, Name: container.name})
	}
	s.setStat(nodeID, &nodeStat{Reachable: true, Containers: known})
}

// waitingListBody is what GET /api/backups/queue answers, as it was sent.
func waitingListBody(t *testing.T, s *Server) string {
	t.Helper()
	recorder := httptest.NewRecorder()
	s.handleListWaitingBackups(recorder, httptest.NewRequest(http.MethodGet, waitingBackupsPath, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("the waiting list answered %d: %s", recorder.Code, recorder.Body.String())
	}
	return strings.TrimSpace(recorder.Body.String())
}

func listWaiting(t *testing.T, s *Server) []WaitingBackup {
	t.Helper()
	var answer waitingBackupsAnswer
	if err := json.Unmarshal([]byte(waitingListBody(t, s)), &answer); err != nil {
		t.Fatal(err)
	}
	return answer.Waiting
}

// onlyWaiting is the one backup the list holds.
func onlyWaiting(t *testing.T, s *Server) WaitingBackup {
	t.Helper()
	waiting := listWaiting(t, s)
	if len(waiting) != 1 {
		t.Fatalf("the list holds %d backup(s), want 1: %+v", len(waiting), waiting)
	}
	return waiting[0]
}

func idsOf(waiting []WaitingBackup) []string {
	ids := make([]string, 0, len(waiting))
	for _, entry := range waiting {
		ids = append(ids, entry.ID)
	}
	return ids
}

func byHandOf(container listedContainer) backup.Options {
	return backup.Options{NodeID: scheduleNodeOne, ContainerID: container.id}
}

// withASession signs the one user in, and gives the session the token its requests
// that change something must carry.
func withASession(t *testing.T, s *Server) {
	t.Helper()
	hash, err := crypto.HashPassword(waitingListPassword)
	if err != nil {
		t.Fatal(err)
	}
	userID, err := s.store.CreateUser(waitingListUser, hash)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateSession(waitingListSession, userID, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := s.store.SetSetting(csrfKey(store.SessionKey(waitingListSession)), waitingListCSRFToken); err != nil {
		t.Fatal(err)
	}
}

func cancelPathOf(id string) string {
	return "/api/backups/" + id + "/cancel"
}

// cancelThroughTheHandler asks the handler itself to cancel a backup.
func cancelThroughTheHandler(s *Server, id string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, cancelPathOf(id), nil)
	request.SetPathValue("id", id)
	recorder := httptest.NewRecorder()
	s.handleCancelBackup(recorder, request)
	return recorder
}

// auditedCancels is every cancel of a backup the audit trail holds.
func auditedCancels(t *testing.T, s *Server) []*store.AuditEntry {
	t.Helper()
	entries, err := s.store.ListAudit(auditEntriesRead)
	if err != nil {
		t.Fatal(err)
	}
	cancels := []*store.AuditEntry{}
	for _, entry := range entries {
		if entry.Action == auditedCancelAction {
			cancels = append(cancels, entry)
		}
	}
	return cancels
}

// onlyAuditedCancel is the one cancel the audit trail holds.
func onlyAuditedCancel(t *testing.T, s *Server) *store.AuditEntry {
	t.Helper()
	cancels := auditedCancels(t, s)
	if len(cancels) != 1 {
		t.Fatalf("the audit trail holds %d cancel(s) of a backup, want 1", len(cancels))
	}
	return cancels[0]
}

// SO-5: nothing listed what was waiting.
func TestTheQueueListsABackupItsScheduleQueued(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, wholeFirstNode())
	s := f.start()
	knowsItsContainers(s, scheduleNodeOne, webContainer)
	before := time.Now().Unix()

	windowFires(s, 0)

	entry := onlyWaiting(t, s)
	rows, err := f.store.ListQueuedJobs()
	if err != nil || len(rows) != 1 {
		t.Fatalf("the catalog's queue holds %d row(s), want 1 (%v)", len(rows), err)
	}
	want := WaitingBackup{
		ID: rows[0].ID, NodeID: scheduleNodeOne, NodeName: "node-" + scheduleNodeOne, Target: webContainer.name,
		ScheduleID: scheduleTestID, ScheduleName: nightlyName, Attempt: firstAttempt,
		QueuedAt: entry.QueuedAt, NotBefore: entry.NotBefore,
	}
	if entry != want {
		t.Errorf("the waiting backup is listed as %+v, want %+v", entry, want)
	}
	if entry.QueuedAt < before || entry.QueuedAt > time.Now().Unix() {
		t.Errorf("it is listed as queued at %d, which is not while the window fired", entry.QueuedAt)
	}
	if entry.NotBefore < entry.QueuedAt {
		t.Errorf("it may start at %d, before it was queued at %d", entry.NotBefore, entry.QueuedAt)
	}
}

// The page reads a list, so an empty queue is an empty list and not a null.
func TestAnEmptyQueueIsListedAsAnEmptyList(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	s := f.start()

	if body := waitingListBody(t, s); body != emptyWaitingList {
		t.Errorf("an empty queue is listed as %s, want %s", body, emptyWaitingList)
	}
}

// The list is names and times. What a backup was asked with (its destinations, the
// mounts and databases chosen, its label) stays with the backup.
func TestTheWaitingListCarriesNothingOfABackupsOptions(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, wholeFirstNode())
	s := f.start()
	options := byHandOf(webContainer)
	options.Destinations = []string{heldByTheOptionsOnly}
	options.IncludeMounts = []string{heldByTheOptionsOnly}
	options.Databases = []string{heldByTheOptionsOnly}
	options.Label = heldByTheOptionsOnly
	s.enqueueBackup("node-"+scheduleNodeOne, options, prioInteractive)
	// Queued by a saved schedule too, so that the fields left out when empty are there.
	windowFires(s, 0)

	body := waitingListBody(t, s)

	if strings.Contains(body, heldByTheOptionsOnly) {
		t.Errorf("the list carries what only the backup's options hold: %s", body)
	}
	var answer struct {
		Waiting []map[string]any `json:"waiting"`
	}
	if err := json.Unmarshal([]byte(body), &answer); err != nil {
		t.Fatal(err)
	}
	fields := map[string]bool{}
	for _, entry := range answer.Waiting {
		for field := range entry {
			fields[field] = true
		}
	}
	listed := make([]string, 0, len(fields))
	for field := range fields {
		listed = append(listed, field)
	}
	slices.Sort(listed)
	if !slices.Equal(listed, waitingBackupFields) {
		t.Errorf("a waiting backup is listed with the fields %v, want %v", listed, waitingBackupFields)
	}
}

// Neighbours: what has started, and what was cancelled, is not waiting.
func TestABackupThatHasStartedIsNoLongerListedAsWaiting(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer, dbContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, wholeFirstNode())
	s := f.start()
	windowFires(s, 0)
	if listed := len(listWaiting(t, s)); listed != 2 {
		t.Fatalf("%d backup(s) are listed after the window, want the 2 it queued", listed)
	}

	started, _ := dispatcherStarts(t, s)

	if entry := onlyWaiting(t, s); entry.ID == started.id {
		t.Errorf("the backup %s is still listed as waiting after it started", started.id)
	}
}

func TestAWaitingBackupThatWasCancelledIsNoLongerListed(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer, dbContainer)
	s := f.start()
	cancelled := s.enqueueBackup("node-"+scheduleNodeOne, byHandOf(webContainer), prioInteractive)
	kept := s.enqueueBackup("node-"+scheduleNodeOne, byHandOf(dbContainer), prioInteractive)

	if !s.cancelBackup(cancelled) {
		t.Fatal("the waiting backup could not be cancelled")
	}

	if entry := onlyWaiting(t, s); entry.ID != kept {
		t.Errorf("the backup %s is listed, want the one that was not cancelled: %s", entry.ID, kept)
	}
}

// The list is in the order the dispatcher starts backups in: a backup asked for by
// hand goes ahead of the scheduled ones that were queued before it.
func TestTheQueueIsListedInTheOrderTheDispatcherStartsIt(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer, dbContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, wholeFirstNode())
	s := f.start()
	windowFires(s, 0)
	byHand := s.enqueueBackup("node-"+scheduleNodeOne, byHandOf(webContainer), prioInteractive)

	listed := idsOf(listWaiting(t, s))

	if len(listed) != 3 || listed[0] != byHand {
		t.Fatalf("the list is %v, want the backup asked for by hand (%s) ahead of the two scheduled ones", listed, byHand)
	}
	started := []string{}
	for range listed {
		job, over := dispatcherStarts(t, s)
		started = append(started, job.id)
		over()
	}
	if !slices.Equal(listed, started) {
		t.Errorf("the list is %v, but the dispatcher started them as %v", listed, started)
	}
}

// A backup that waits for its next attempt is due later than one that waits for a
// slot. It is listed after that one although it was queued before it, with the
// attempt it is and when it is due.
func TestAWaitingRetryIsListedAfterWhatIsDueWithItsAttemptAndWhenItIsDue(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, wholeFirstNode())
	s := f.start()
	windowFires(s, 0)
	failed, over := dispatcherStarts(t, s)
	s.scheduleBackupRetry(failed, errNodeBlip, retryIsDueIn)
	over()
	s.runScheduleTargets(scheduleByHand(otherScheduleID))

	waiting := listWaiting(t, s)

	if len(waiting) != 2 {
		t.Fatalf("the list holds %d backup(s), want the one that is due and the retry", len(waiting))
	}
	due, retry := waiting[0], waiting[1]
	if due.ScheduleID != otherScheduleID || due.Attempt != firstAttempt {
		t.Errorf("the first listed is attempt %d for the schedule %q, want the first try the schedule %q queued after the retry", due.Attempt, due.ScheduleID, otherScheduleID)
	}
	if retry.ScheduleID != scheduleTestID || retry.ScheduleName != nightlyName || retry.Attempt != secondAttempt {
		t.Errorf("the retry is listed as attempt %d for the schedule %q (%q), want attempt %d for the one whose backup failed", retry.Attempt, retry.ScheduleID, retry.ScheduleName, secondAttempt)
	}
	pause := retry.NotBefore - retry.QueuedAt
	wanted := int64(retryIsDueIn / time.Second)
	if pause < wanted-clockSecondsOfSlack || pause > wanted {
		t.Errorf("the retry is listed as due %d s after it was queued, want %d", pause, wanted)
	}
}

func TestAWaitingBackupNobodyScheduledIsListedWithoutASchedule(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, wholeFirstNode())
	s := f.start()
	s.enqueueBackup("node-"+scheduleNodeOne, byHandOf(webContainer), prioInteractive)

	entry := onlyWaiting(t, s)

	if entry.ScheduleID != "" || entry.ScheduleName != "" {
		t.Errorf("a backup nobody scheduled is listed for the schedule %q (%q)", entry.ScheduleID, entry.ScheduleName)
	}
}

// A schedule can be deleted while its backup waits, and the single schedule of
// older installs was never saved under a name. Both are listed as scheduled.
func TestAWaitingBackupWhoseScheduleHasNoNameIsStillListedAsScheduled(t *testing.T) {
	t.Run("the schedule was deleted since", func(t *testing.T) {
		f := newScheduleFleet(t)
		f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
		f.saveDueSchedule(onTimeWindowAge, 1, wholeFirstNode())
		s := f.start()
		windowFires(s, 0)
		if err := f.store.DeleteSchedule(scheduleTestID); err != nil {
			t.Fatal(err)
		}

		entry := onlyWaiting(t, s)

		if entry.ScheduleID != scheduleTestID || entry.ScheduleName != "" {
			t.Errorf("it is listed for the schedule %q (%q), want %q and no name", entry.ScheduleID, entry.ScheduleName, scheduleTestID)
		}
	})
	t.Run("the single schedule queued it", func(t *testing.T) {
		f := newScheduleFleet(t)
		f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
		s := f.start()
		s.runSchedule(Policy{Schedule: scheduleByHand("")})

		entry := onlyWaiting(t, s)

		if entry.ScheduleID != unsavedScheduleQueueName || entry.ScheduleName != "" {
			t.Errorf("it is listed for the schedule %q (%q), want %q and no name", entry.ScheduleID, entry.ScheduleName, unsavedScheduleQueueName)
		}
	})
}

func TestAWaitingBackupOfAVolumeIsListedByTheVolumesName(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	s := f.start()
	knowsItsContainers(s, scheduleNodeOne, webContainer)
	s.enqueueBackup("node-"+scheduleNodeOne, backup.Options{NodeID: scheduleNodeOne, VolumeOnly: volumeBackedUpAlone}, prioInteractive)

	if entry := onlyWaiting(t, s); entry.Target != volumeBackedUpAlone {
		t.Errorf("a volume-only backup is listed as %q, want the volume: %q", entry.Target, volumeBackedUpAlone)
	}
}

// A container the inventory has not seen is still listed, under the name the logs
// and the notifications give its backup.
func TestAWaitingBackupOfAContainerTheInventoryDoesNotKnowIsStillListed(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	s := f.start()
	queued := s.enqueueBackup("node-"+scheduleNodeOne, byHandOf(webContainer), prioInteractive)

	if entry := onlyWaiting(t, s); entry.Target != queued[:shortBackupIDLength] {
		t.Errorf("it is listed as %q, want the start of its backup's id: %q", entry.Target, queued[:shortBackupIDLength])
	}
}

// The queue is read back at start, and listed with what it was queued with.
func TestTheQueueReadBackAtStartIsListedWithItsScheduleAndItsTimes(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, wholeFirstNode())
	first := f.start()
	windowFires(first, 0)
	beforeTheRestart := onlyWaiting(t, first)
	restarted := f.start()
	knowsItsContainers(restarted, scheduleNodeOne, webContainer)

	restarted.resumeQueuedJobs()

	entry := onlyWaiting(t, restarted)
	if entry.ID != beforeTheRestart.ID || entry.ScheduleID != scheduleTestID || entry.ScheduleName != nightlyName || entry.Target != webContainer.name {
		t.Errorf("after the restart it is listed as %+v, want the backup %s of %s for %s", entry, beforeTheRestart.ID, webContainer.name, nightlyName)
	}
	if drift := entry.QueuedAt - beforeTheRestart.QueuedAt; drift < -clockSecondsOfSlack || drift > clockSecondsOfSlack {
		t.Errorf("after the restart it is listed as queued at %d, want %d as before", entry.QueuedAt, beforeTheRestart.QueuedAt)
	}
	if entry.NotBefore != beforeTheRestart.NotBefore {
		t.Errorf("after the restart it may start at %d, want %d as before", entry.NotBefore, beforeTheRestart.NotBefore)
	}
}

// The route is the routed handler's: behind the session, and not taken for a
// backup whose id is "queue".
func TestTheWaitingListIsServedToASignedInSessionOnly(t *testing.T) {
	s := newTestServer(t)
	withASession(t, s)
	routed := s.Handler(fstest.MapFS{})
	ask := func(signedIn bool) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, waitingBackupsPath, nil)
		if signedIn {
			request.AddCookie(&http.Cookie{Name: sessionCookie, Value: waitingListSession})
		}
		recorder := httptest.NewRecorder()
		routed.ServeHTTP(recorder, request)
		return recorder
	}

	if refused := ask(false); refused.Code != http.StatusUnauthorized || strings.Contains(refused.Body.String(), "waiting") {
		t.Errorf("without a session the list answered %d: %s", refused.Code, refused.Body.String())
	}
	served := ask(true)
	if body := strings.TrimSpace(served.Body.String()); served.Code != http.StatusOK || body != emptyWaitingList {
		t.Errorf("with a session the list answered %d: %s, want 200 and %s", served.Code, body, emptyWaitingList)
	}
}

// The list names the fleet's containers and schedules, so it is read with the
// scopes the list of backups is read with.
func TestTheWaitingListIsReadWithTheScopesThatReadBackups(t *testing.T) {
	if len(scopesAndWhetherTheyReadTheList) != len(validScopes) {
		t.Fatalf("%d scopes are tried, and a token can hold %d", len(scopesAndWhetherTheyReadTheList), len(validScopes))
	}
	for scope, mayRead := range scopesAndWhetherTheyReadTheList {
		if allowed := tokenAllows(scope, http.MethodGet, waitingBackupsPath); allowed != mayRead {
			t.Errorf("a token of the %q scope reading the waiting list: allowed is %t, want %t", scope, allowed, mayRead)
		}
	}
}

// ---------------------------------------------------------------------------
// Cancelling a backup that waits, which the page's list offers for each of them.
// ---------------------------------------------------------------------------

// A backup that is cancelled while it waits never has a record its id could be
// looked up in. The audit trail is all that is left of it, so it says what it was.
func TestAWaitingBackupThatIsCancelledIsNamedInTheAuditTrail(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	s := f.start()
	knowsItsContainers(s, scheduleNodeOne, webContainer)
	waiting := s.enqueueBackup("node-"+scheduleNodeOne, byHandOf(webContainer), prioInteractive)

	answer := cancelThroughTheHandler(s, waiting)

	if answer.Code != http.StatusAccepted {
		t.Fatalf("the cancel answered %d: %s", answer.Code, answer.Body.String())
	}
	if listed := len(listWaiting(t, s)); listed != 0 {
		t.Errorf("%d backup(s) are still listed as waiting after the cancel", listed)
	}
	if rows, err := f.store.ListQueuedJobs(); err != nil || len(rows) != 0 {
		t.Errorf("the catalog's queue holds %d row(s) after the cancel, so a restart would queue the backup again (%v)", len(rows), err)
	}
	entry := onlyAuditedCancel(t, s)
	wanted := webContainer.name + " on node-" + scheduleNodeOne + auditedAsWaiting
	if entry.Target != waiting || entry.Detail != wanted {
		t.Errorf("the audit trail has the cancel of %q as %q, want the cancel of %q as %q", entry.Target, entry.Detail, waiting, wanted)
	}
}

// Neighbour: a backup that is cancelled once it has started has a record that says
// so, and its cancel is audited as it was before.
func TestARunningBackupThatIsCancelledIsAuditedAsBefore(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	s := f.start()
	_, stop := context.WithCancel(context.Background())
	s.jobMu.Lock()
	s.jobs[runningBackupID] = &backupJob{nodeID: scheduleNodeOne, containerID: webContainer.id, cancel: stop}
	s.jobMu.Unlock()

	answer := cancelThroughTheHandler(s, runningBackupID)

	if answer.Code != http.StatusAccepted {
		t.Fatalf("the cancel answered %d: %s", answer.Code, answer.Body.String())
	}
	if entry := onlyAuditedCancel(t, s); entry.Target != runningBackupID || entry.Detail != "" {
		t.Errorf("the audit trail has the cancel of %q as %q, want the cancel of %q and nothing more", entry.Target, entry.Detail, runningBackupID)
	}
}

// Neighbour: a cancel of a backup that is not there, such as the second of two
// cancels from two tabs, is refused and leaves nothing in the audit trail.
func TestACancelOfABackupThatIsNotThereIsRefusedAndNotAudited(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	s := f.start()

	answer := cancelThroughTheHandler(s, backupNobodyHas)

	if answer.Code != http.StatusNotFound || !strings.Contains(answer.Body.String(), cancelRefusedSaying) {
		t.Errorf("the cancel answered %d: %s, want 404 and %q", answer.Code, answer.Body.String(), cancelRefusedSaying)
	}
	if cancels := auditedCancels(t, s); len(cancels) != 0 {
		t.Errorf("the audit trail holds %d cancel(s) of a backup that was not there", len(cancels))
	}
}

// The page's button goes through the routed handler: behind the session, and
// refused without the token the session's page sends. The audit trail says who.
func TestAWaitingBackupIsCancelledThroughTheRouteWithTheSessionsToken(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	s := f.start()
	withASession(t, s)
	waiting := s.enqueueBackup("node-"+scheduleNodeOne, byHandOf(webContainer), prioInteractive)
	routed := s.Handler(fstest.MapFS{})
	ask := func(token string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, cancelPathOf(waiting), nil)
		request.AddCookie(&http.Cookie{Name: sessionCookie, Value: waitingListSession})
		request.Header.Set(csrfHeader, token)
		recorder := httptest.NewRecorder()
		routed.ServeHTTP(recorder, request)
		return recorder
	}

	if refused := ask(tokenOfAnotherSession); refused.Code != http.StatusForbidden {
		t.Errorf("with a token that is not the session's the cancel answered %d: %s", refused.Code, refused.Body.String())
	}
	if listed := len(listWaiting(t, s)); listed != 1 {
		t.Fatalf("%d backup(s) wait after a cancel that was refused, want the 1 that was queued", listed)
	}
	if accepted := ask(waitingListCSRFToken); accepted.Code != http.StatusAccepted {
		t.Fatalf("with the session's token the cancel answered %d: %s", accepted.Code, accepted.Body.String())
	}
	if listed := len(listWaiting(t, s)); listed != 0 {
		t.Errorf("%d backup(s) are still listed as waiting after the cancel", listed)
	}
	if entry := onlyAuditedCancel(t, s); entry.Actor != waitingListUser || entry.Target != waiting {
		t.Errorf("the audit trail has the cancel as made by %q of %q, want by %q of %q", entry.Actor, entry.Target, waitingListUser, waiting)
	}
	if again := ask(waitingListCSRFToken); again.Code != http.StatusNotFound {
		t.Errorf("a second cancel of the same backup answered %d: %s, want 404", again.Code, again.Body.String())
	}
}

// Neighbour: the button is the page's. No API token may cancel a backup, whatever
// its scope, as before.
func TestNoAPITokenMayCancelABackup(t *testing.T) {
	for scope := range validScopes {
		if tokenAllows(scope, http.MethodPost, cancelPathOf(runningBackupID)) {
			t.Errorf("a token of the %q scope may cancel a backup", scope)
		}
	}
}
