package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"dockback/internal/backup"
	"dockback/internal/dockercli"
	"dockback/internal/notify"
	"dockback/internal/store"
)

// DBC-009: what shutdown waits for and what it refuses, seen from outside. These
// start the work the way a client or the dispatcher does, on a temporary catalog, a
// temporary local store and a directory standing in for the destination.

const (
	// slowArchiveBytes at slowUploadMbps is several seconds of upload, so a send is
	// still in flight when shutdown begins.
	slowArchiveBytes = 1 << 20
	slowUploadMbps   = "1"
	// uploadStartedLine is what the engine logs as it begins to send an archive.
	uploadStartedLine = "Mirroring to"
	rotationWaitLine  = "Waiting for the master-key rotation"
	drainLimit        = 30 * time.Second
	// waitingRunDrainLimit is ample for a run that is only waiting to be told to
	// stop, and short enough to show one that sleeps through it.
	waitingRunDrainLimit = 3 * time.Second
	stillDrainingFor     = 150 * time.Millisecond
	settleLimit          = time.Minute
	settlePollEvery      = 10 * time.Millisecond
	claimedJobID         = "j1"
	waitingRunID         = "stack:shop"
)

func slowDestination(_ *store.Destination, settings map[string]string) {
	settings["max_upload_mbps"] = slowUploadMbps
}

func (f *backfillFixture) makeArchiveLarge(t *testing.T, backupID string) {
	t.Helper()
	if _, err := f.local.Put(context.Background(), backfillArchiveKey(backupID), bytes.NewReader(make([]byte, slowArchiveBytes))); err != nil {
		t.Fatal(err)
	}
}

func (f *backfillFixture) ask(handler http.HandlerFunc, pathID string) int {
	request := httptest.NewRequest(http.MethodPost, "/", nil)
	request.SetPathValue("id", pathID)
	answered := httptest.NewRecorder()
	handler(answered, request)
	return answered.Code
}

func (f *backfillFixture) askToMirror(backupID string) int {
	return f.ask(f.server.handleMirrorBackup, backupID)
}

func (f *backfillFixture) askToVerify(backupID string) int {
	return f.ask(f.server.handleVerifyBackup, backupID)
}

func (f *backfillFixture) askToBackfill() int {
	return f.ask(f.server.handleBackfillDestination, backfillDestID)
}

func (f *backfillFixture) mirroring(backupID string) bool {
	_, inFlight := f.server.mirrorInFlight.Load(backupID)
	return inFlight
}

func (f *backfillFixture) backfilling() bool {
	return f.server.backfillGet(backfillDestID).Running
}

func (f *backfillFixture) lastVerified(t *testing.T, backupID string) int64 {
	t.Helper()
	b, err := f.server.store.GetBackup(backupID)
	if err != nil {
		t.Fatal(err)
	}
	return b.LastVerifiedAt
}

func (f *backfillFixture) audited(t *testing.T, action string) bool {
	t.Helper()
	entries, err := f.server.store.ListAudit(50)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Action == action {
			return true
		}
	}
	return false
}

// settled waits for background work a test started to end, so that it is not
// still writing when the test's temporary directories go.
func settled(stillRunning func() bool) {
	deadline := time.Now().Add(settleLimit)
	for stillRunning() && time.Now().Before(deadline) {
		time.Sleep(settlePollEvery)
	}
}

func waitUntil(t *testing.T, what string, reached func() bool) {
	t.Helper()
	deadline := time.Now().Add(settleLimit)
	for !reached() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(settlePollEvery)
	}
}

// engineLog is what the engine wrote, and which of it came after the drain
// returned. In the running server each of these lines is a write to the catalog.
type engineLog struct {
	mu        sync.Mutex
	drained   bool
	late      []string
	uploading chan struct{}
	started   sync.Once
}

func watchEngineLog(f *backfillFixture) *engineLog {
	watch := &engineLog{uploading: make(chan struct{})}
	f.server.engine.Log = watch.write
	return watch
}

func (l *engineLog) write(_, _, message string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.drained {
		l.late = append(l.late, message)
	}
	if strings.Contains(message, uploadStartedLine) {
		l.started.Do(func() { close(l.uploading) })
	}
}

func (l *engineLog) waitForUpload(t *testing.T) {
	t.Helper()
	select {
	case <-l.uploading:
	case <-time.After(settleLimit):
		t.Fatal("the send never began")
	}
}

func (l *engineLog) markDrained() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.drained = true
}

func (l *engineLog) afterTheDrain() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.late...)
}

func drain(s *Server, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	return s.Shutdown(ctx)
}

func drainInBackground(s *Server) <-chan error {
	drained := make(chan error, 1)
	go func() { drained <- drain(s, drainLimit) }()
	return drained
}

func mustStillBeDraining(t *testing.T, drained <-chan error, because string) {
	t.Helper()
	select {
	case err := <-drained:
		t.Fatalf("shutdown returned (%v) although %s", err, because)
	case <-time.After(stillDrainingFor):
	}
}

func mustHaveDrained(t *testing.T, drained <-chan error) {
	t.Helper()
	select {
	case err := <-drained:
		if err != nil {
			t.Fatalf("a clean drain returned %v", err)
		}
	case <-time.After(drainLimit):
		t.Fatal("shutdown never saw the work end")
	}
}

// The delayed mirror: a send is in flight when shutdown begins. Shutdown stops it
// and returns only once it has unwound, and nothing is written afterwards.
func TestShutdownWaitsForAMirrorInFlight(t *testing.T) {
	f := newBackfillFixture(t, slowDestination)
	f.addBackup(t, "b1", "", 1)
	f.makeArchiveLarge(t, "b1")
	written := watchEngineLog(f)
	t.Cleanup(func() { settled(func() bool { return f.mirroring("b1") }) })
	if code := f.askToMirror("b1"); code != http.StatusAccepted {
		t.Fatalf("the mirror was not accepted: %d", code)
	}
	written.waitForUpload(t)

	err := drain(f.server, drainLimit)
	written.markDrained()

	if err != nil {
		t.Fatalf("shutdown did not drain: %v", err)
	}
	if f.mirroring("b1") {
		t.Fatal("shutdown returned while the mirror was still running")
	}
	if late := written.afterTheDrain(); len(late) != 0 {
		t.Errorf("written after the drain returned: %q", late)
	}
	b, err := f.server.store.GetBackup("b1")
	if err != nil {
		t.Fatal(err)
	}
	if hasHealthyDestCopy(b, backfillDestID) {
		t.Errorf("a send that was stopped is not a finished copy: %s", b.LocationsJSON)
	}
}

func TestAMirrorAskedForWhileRunningIsSent(t *testing.T) {
	f := newBackfillFixture(t, nil)
	f.addBackup(t, "b1", "", 1)

	if code := f.askToMirror("b1"); code != http.StatusAccepted {
		t.Fatalf("the mirror was not accepted: %d", code)
	}
	waitUntil(t, "the mirror to end", func() bool { return !f.mirroring("b1") })

	if sent := f.copyOnDestination(t, "b1"); !sent.Healthy() {
		t.Errorf("the copy did not arrive: %+v", sent)
	}
}

// Once shutdown has begun, a request for owned work is told so and starts nothing.
// Each of these used to be accepted, and ran after the drain had returned.
func TestNoSendSweepOrVerifyStartsOnceShutdownHasBegun(t *testing.T) {
	f := newBackfillFixture(t, nil)
	f.addBackup(t, "b1", "", 1)
	t.Cleanup(func() { settled(func() bool { return f.mirroring("b1") || f.backfilling() }) })
	if err := drain(f.server, drainLimit); err != nil {
		t.Fatal(err)
	}

	answers := map[string]int{
		"a mirror":   f.askToMirror("b1"),
		"a backfill": f.askToBackfill(),
		"a verify":   f.askToVerify("b1"),
	}

	for what, code := range answers {
		if code != http.StatusServiceUnavailable {
			t.Errorf("%s asked for during shutdown was answered %d, want %d", what, code, http.StatusServiceUnavailable)
		}
	}
	if f.mirroring("b1") || f.backfilling() {
		t.Error("work was started after shutdown had begun")
	}
	for _, action := range []string{"backup.mirror", "destination.backfill", "backup.verify"} {
		if f.audited(t, action) {
			t.Errorf("%s was recorded as started", action)
		}
	}
}

// A sweep cut short by shutdown stops at the send in flight. That send and the
// backups it did not reach are not failures, and it does not report as finished.
func TestShutdownStopsABackfillWithoutFailingWhatItDidNotFinish(t *testing.T) {
	f := newBackfillFixture(t, slowDestination)
	f.addBackup(t, "first", "", 1)
	f.makeArchiveLarge(t, "first")
	f.addBackup(t, "second", "", 2)
	written := watchEngineLog(f)
	t.Cleanup(func() { settled(f.backfilling) })
	if code := f.askToBackfill(); code != http.StatusAccepted {
		t.Fatalf("the backfill was not accepted: %d", code)
	}
	written.waitForUpload(t)

	err := drain(f.server, drainLimit)
	written.markDrained()

	if err != nil {
		t.Fatalf("shutdown did not drain: %v", err)
	}
	state := f.server.backfillGet(backfillDestID)
	if state.Running {
		t.Fatal("shutdown returned while the backfill was still running")
	}
	if counted := state.Done + state.Failed + state.Refused + state.Deferred + state.AlreadyHealthy; counted != 0 {
		t.Errorf("nothing was finished, so nothing is counted: %+v", state)
	}
	mustSay(t, "the queue log", f.lastQueueLine(t), "interrupted by DockBack stopping")
	if !f.audited(t, "destination.backfill.interrupted") || f.audited(t, backfillDoneAction) {
		t.Error("the sweep must be recorded as interrupted, not as done")
	}
	if alerts := alertsOfKind(t, f.server, notify.KindNoOffsite); len(alerts) != 0 {
		t.Errorf("a sweep cut short by shutdown is not a failed one: %+v", alerts)
	}
	if late := written.afterTheDrain(); len(late) != 0 {
		t.Errorf("written after the drain returned: %q", late)
	}
}

func TestAVerifyAskedForWhileRunningIsRecorded(t *testing.T) {
	f := newBackfillFixture(t, nil)
	f.addBackup(t, "b1", "", 1)

	if code := f.askToVerify("b1"); code != http.StatusAccepted {
		t.Fatalf("the verify was not accepted: %d", code)
	}

	waitUntil(t, "the verify to be recorded", func() bool { return f.lastVerified(t, "b1") != 0 })
}

func scrubEveryDay(t *testing.T, f *backfillFixture) {
	t.Helper()
	if err := f.server.store.SetSetting(scrubIntervalKey, "1"); err != nil {
		t.Fatal(err)
	}
}

func TestAScrubCycleReadsWhatIsDueWhileRunning(t *testing.T) {
	f := newBackfillFixture(t, nil)
	f.addBackup(t, "b1", "", 1)
	scrubEveryDay(t, f)

	f.server.scrubTick()

	if f.lastVerified(t, "b1") == 0 {
		t.Error("the copy that was due was not read")
	}
}

func TestNoScrubCycleStartsOnceShutdownHasBegun(t *testing.T) {
	f := newBackfillFixture(t, nil)
	f.addBackup(t, "b1", "", 1)
	scrubEveryDay(t, f)
	if err := drain(f.server, drainLimit); err != nil {
		t.Fatal(err)
	}

	f.server.scrubTick()

	if f.lastVerified(t, "b1") != 0 {
		t.Error("a copy was read, and its verdict saved, after the drain had returned")
	}
}

// claimedJob is a server whose dispatcher has just claimed its one queued job.
// The job was canceled while it waited, so its run goes straight to its cleanup
// and needs no node.
func claimedJob(t *testing.T) (*Server, *queuedJob, *dynSem) {
	t.Helper()
	s := &Server{
		store:     testStore(t),
		locks:     newOpLocks(),
		backupSem: newDynSem(1),
		jobs:      map[string]*backupJob{claimedJobID: {canceled: true}},
		queueSig:  make(chan struct{}, 1),
		queue:     []*queuedJob{{id: claimedJobID, nodeID: "n1", stackKey: "n1/shop", ctrKey: "n1/web"}},
	}
	if err := s.store.SaveQueuedJob(store.QueuedJobRow{ID: claimedJobID, NodeID: "n1", NodeName: "node", OptsJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	s.backupSem.acquire()
	job, slot, _ := s.takeEligible()
	if job == nil {
		t.Fatal("the queued job should be claimed")
	}
	return s, job, slot
}

func queueRows(t *testing.T, s *Server) int {
	t.Helper()
	rows, err := s.store.ListQueuedJobs()
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

// A job is owned work from the moment it is claimed, not from when its run gets
// going: shutdown that begins in between waits for it.
func TestShutdownWaitsForAJobThatWasAlreadyClaimed(t *testing.T) {
	s, job, slot := claimedJob(t)
	drained := drainInBackground(s)
	mustStillBeDraining(t, drained, "a job had been claimed and had not run yet")

	s.runQueued(job, slot)

	mustHaveDrained(t, drained)
	if left := queueRows(t, s); left != 0 {
		t.Errorf("the job's queue row was still in the catalog when the drain returned: %d", left)
	}
}

// The cleanup barrier: the job has left the registry and is held at releasing its
// lock. The lifecycle's count must still be held there.
func TestShutdownWaitsForAJobToFinishCleaningUp(t *testing.T) {
	s, job, slot := claimedJob(t)
	s.locks.mu.Lock()
	letTheJobFinish := sync.OnceFunc(s.locks.mu.Unlock)
	t.Cleanup(letTheJobFinish)
	ran := make(chan struct{})
	go func() {
		defer close(ran)
		s.runQueued(job, slot)
	}()
	waitUntil(t, "the job to leave the registry", func() bool {
		s.jobMu.Lock()
		defer s.jobMu.Unlock()
		_, registered := s.jobs[claimedJobID]
		return !registered
	})

	drained := drainInBackground(s)
	mustStillBeDraining(t, drained, "the job was still releasing its lock")
	letTheJobFinish()

	mustHaveDrained(t, drained)
	<-ran
}

// rotationHeldServer is a server whose master key is being rotated, so a run that
// writes archives outside the queue has to wait.
func rotationHeldServer(t *testing.T) *Server {
	t.Helper()
	s := rotateTestServer(t)
	s.locks = newOpLocks()
	s.engine.Reg = dockercli.NewRegistry()
	s.notifier = notify.New(func() (notify.Config, error) { return notify.Config{}, nil }, func(string, string) {})
	release, held := s.holdBackupsForRotation()
	if !held {
		t.Fatal("the rotation should hold backups")
	}
	t.Cleanup(release)
	return s
}

// A run waiting for a rotation used to sleep without watching for the process
// stopping, so it held shutdown until the drain deadline.
func TestAStackSnapshotWaitingForARotationStopsWithTheProcess(t *testing.T) {
	s := rotationHeldServer(t)
	if !s.startConsistentStackBackup("n1", "shop", nil, "", func(cid, name string) backup.Options { return backup.Options{} }, nil) {
		t.Fatal("the snapshot must be accepted and wait")
	}
	waitForRunLogLine(t, s, waitingRunID, rotationWaitLine)

	err := drain(s, waitingRunDrainLimit)

	if err != nil {
		t.Fatalf("shutdown was held by a run that was only waiting: %v", err)
	}
	if runLogHas(s, waitingRunID, "App-consistent snapshot:") {
		t.Error("the snapshot must not begin once it has been stopped")
	}
	if !runLogHas(s, waitingRunID, "did not start") {
		t.Error("the run's log must say that it did not start")
	}
	if counted := s.outsideQueueRuns.Load(); counted != 0 {
		t.Errorf("a run that never started is still counted for the rotation: %d", counted)
	}
}

func TestARestoreWaitingForARotationStopsWithTheProcess(t *testing.T) {
	s := rotationHeldServer(t)
	began := make(chan bool, 1)
	go func() {
		_, _, ok := s.beginRestoreRun(context.Background(), waitingRunID, "stack shop", "", time.Hour, "")
		began <- ok
	}()
	waitForRunLogLine(t, s, waitingRunID, rotationWaitLine)

	err := drain(s, waitingRunDrainLimit)

	if err != nil {
		t.Fatalf("shutdown was held by a restore that was only waiting: %v", err)
	}
	if <-began {
		t.Fatal("a restore stopped while it waited must not start")
	}
	if !runLogHas(s, waitingRunID, "interrupted by DockBack stopping") {
		t.Error("the run's log must say what stopped it")
	}
	s.restoreMu.Lock()
	defer s.restoreMu.Unlock()
	if len(s.restores) != 0 {
		t.Errorf("a restore that never started is still registered: %d", len(s.restores))
	}
}
