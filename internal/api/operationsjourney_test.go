package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"dockback/internal/backup"
	"dockback/internal/config"
	"dockback/internal/dockercli"
	"dockback/internal/egress"
	"dockback/internal/notify"
	"dockback/internal/store"
)

// The "Scheduling and operations" release gate, the part of it that needs no Docker
// daemon: the server as main.go builds it, behind a loopback socket, a browser
// profile with two tabs, fake Docker daemons on loopback sockets of their own, and
// a clock the journey steps.
//
// A journey says what an operator would expect, so one that fails names a fault in
// DockBack. The seven they found when they were written, SO-1 to SO-7, are fixed,
// and each has quick tests of its own in the ordinary suite. The journeys stay
// opt-in because they take minutes, and because the clock-change journeys follow
// the zone the process runs in, so they are run once per zone:
//
//	DOCKBACK_OPERATIONS_JOURNEYS=1 TZ=America/New_York go test -race -tags testhooks ./internal/api -run '^TestJourney'

const (
	operationsJourneysSwitch = "DOCKBACK_OPERATIONS_JOURNEYS"

	journeyAdmin         = "admin"
	journeyPassword      = "journey-password-not-a-secret"
	journeyMasterKeyByte = 0x4a
	journeyMasterKeySize = 32
	journeyBackupSlots   = 3
	journeyNodeSlots     = 2
	journeyFirstNode     = "j1"
	journeySecondNode    = "j2"
	journeySilentNode    = "j3"
	journeyScheduleName  = "Nightly"
	journeySSHPassword   = `{"password":"journey"}`
	journeyRestoreRun    = "journey-restore"
	journeyRestoreDone   = "Restore completed"

	loginPath     = "/api/login"
	schedulesPath = "/api/schedules"
	backupsPath   = "/api/backups"
	nodesPath     = "/api/nodes"
	logStreamPath = "/api/logs/stream"
	restoresPath  = "/api/restores"
	runSuffix     = "/run"
	statusSuffix  = "/status"

	runDoneEventName = "run.done"
	auditEntriesRead = 200
	alertsRead       = 200

	// schedulerTickEvery is what startScheduler ticks at.
	schedulerTickEvery = 30 * time.Second
	scheduleTimeLayout = "15:04"
	calendarDayLayout  = "2006-01-02"
	changeLayout       = "2006-01-02 15:04 MST"
	// The clock changes looked at are those of the year after this was written.
	clockChangeYear = 2027
	// A journey around a clock change runs from noon three days before it to noon
	// three days after, which leaves five whole days in between.
	daysAroundAChange   = 3
	wholeDaysEitherSide = 2
	noonHour            = 12
	// awayFromTheChange is far enough from a clock change for a time of day to be
	// an ordinary one on that day.
	awayFromTheChange  = 6 * time.Hour
	hourlyCron         = "0 * * * *"
	hoursOfHourlyRuns  = 6
	streamsOpenedPerGo = 4

	// promptAnswer is how long a request that has nothing to wait for may take.
	promptAnswer = 5 * time.Second
	// A tab gives up on a request well after every bound a journey checks.
	tabGivesUpAfter = 2 * time.Minute
	// listGivesUpWithin is scheduleListTimeout and the refresh's own limit, with
	// room for a loaded machine.
	listGivesUpWithin = scheduleListTimeout + 15*time.Second
	// silentConnectLetGoWithin is the SSH handshake's limit, with the same room.
	silentConnectLetGoWithin = 50 * time.Second
	backOffIsOverWithin      = time.Minute
)

var errAnswerLost = errors.New("the answer was lost on its way back")

// answerLost carries a request to the server, lets the server answer in full, and
// then loses the answer: the client is told of a network failure.
type answerLost struct{ carried http.RoundTripper }

func (lost answerLost) RoundTrip(request *http.Request) (*http.Response, error) {
	answer, err := lost.carried.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	_, _ = io.Copy(io.Discard, answer.Body)
	_ = answer.Body.Close()
	return nil, errAnswerLost
}

// journeyNode is a fake Docker daemon on a loopback socket. One that has stalled
// still accepts a connection and then says nothing.
type journeyNode struct {
	address string
	listing []byte
	answers chan struct{}
	resume  sync.Once
	waiting atomic.Int32
}

func (node *journeyNode) answerAgain() {
	node.resume.Do(func() { close(node.answers) })
}

func (node *journeyNode) serve(w http.ResponseWriter, r *http.Request) {
	node.waiting.Add(1)
	select {
	case <-node.answers:
		node.waiting.Add(-1)
	case <-r.Context().Done():
		node.waiting.Add(-1)
		return
	}
	w.Header().Set("API-Version", fakeDockerAPIVersion)
	w.Header().Set("Content-Type", "application/json")
	if strings.HasSuffix(r.URL.Path, containerListPath) {
		_, _ = w.Write(node.listing)
	}
}

// silentServer accepts connections and never speaks: an SSH server that has
// stalled before its banner.
type silentServer struct {
	listener net.Listener
	open     atomic.Int32
}

func (silent *silentServer) accept() {
	for {
		connection, err := silent.listener.Accept()
		if err != nil {
			return
		}
		silent.open.Add(1)
		go silent.holdUntilThePeerLetsGo(connection)
	}
}

func (silent *silentServer) holdUntilThePeerLetsGo(connection net.Conn) {
	_, _ = io.Copy(io.Discard, connection)
	_ = connection.Close()
	silent.open.Add(-1)
}

// operationsDesk is one DockBack, built the way main.go builds it, and its nodes.
type operationsDesk struct {
	t       *testing.T
	server  *Server
	store   *store.Store
	address string
}

func requireOperationsJourneys(t *testing.T) {
	t.Helper()
	if os.Getenv(operationsJourneysSwitch) == "" {
		t.Skipf("an operations journey: set %s=1 to run it", operationsJourneysSwitch)
	}
}

func openOperationsDesk(t *testing.T) *operationsDesk {
	t.Helper()
	requireOperationsJourneys(t)
	catalog := testStore(t)
	if _, _, err := EnsureAdmin(catalog, journeyAdmin, journeyPassword, 0); err != nil {
		t.Fatal(err)
	}
	settings := &config.Config{
		DataDir: t.TempDir(), BackupsDir: t.TempDir(), TmpDir: t.TempDir(), WorkDir: t.TempDir(),
		EncryptionKey:        bytes.Repeat([]byte{journeyMasterKeyByte}, journeyMasterKeySize),
		MaxConcurrentBackups: journeyBackupSlots, MaxConcurrentPerNode: journeyNodeSlots,
	}
	server := New(settings, catalog, dockercli.NewRegistry())
	page := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<!doctype html>")}}
	web := httptest.NewServer(server.Handler(page))
	t.Cleanup(func() {
		web.Close()
		_ = drain(server, drainLimit)
		egress.SetObserver(nil)
	})
	return &operationsDesk{t: t, server: server, store: catalog, address: web.URL}
}

func (desk *operationsDesk) recordNode(id, transport, address string, secret []byte) {
	desk.t.Helper()
	if err := desk.store.UpsertNode(&store.Node{ID: id, Name: "node-" + id, Transport: transport, Address: address}); err != nil {
		desk.t.Fatal(err)
	}
	desk.server.reg.Set(dockercli.NodeConn{ID: id, Transport: transport, Address: address, Secret: secret})
}

func (desk *operationsDesk) addNode(id string, stalled bool, containers ...listedContainer) *journeyNode {
	desk.t.Helper()
	node := &journeyNode{listing: containerListJSON(desk.t, containers), answers: make(chan struct{})}
	if !stalled {
		node.answerAgain()
	}
	daemon := httptest.NewServer(http.HandlerFunc(node.serve))
	desk.t.Cleanup(func() {
		node.answerAgain()
		daemon.Close()
	})
	node.address = "tcp://" + daemon.Listener.Addr().String()
	desk.recordNode(id, dockercli.TransportTCPProxy, node.address, nil)
	return node
}

func (desk *operationsDesk) addNodeBehindASilentServer(id string) *silentServer {
	desk.t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		desk.t.Fatal(err)
	}
	silent := &silentServer{listener: listener}
	go silent.accept()
	desk.t.Cleanup(func() { _ = listener.Close() })
	desk.recordNode(id, dockercli.TransportSSH, "ssh://root@"+listener.Addr().String(), []byte(journeySSHPassword))
	return silent
}

// queuedBackupsOf is how many backups of a container are waiting in the queue.
func (desk *operationsDesk) queuedBackupsOf(containerID string) int {
	desk.t.Helper()
	rows, err := desk.store.ListQueuedJobs()
	if err != nil {
		desk.t.Fatal(err)
	}
	queued := 0
	for _, row := range rows {
		var options backup.Options
		if err := json.Unmarshal([]byte(row.OptsJSON), &options); err != nil {
			desk.t.Fatal(err)
		}
		if options.ContainerID == containerID {
			queued++
		}
	}
	return queued
}

func (desk *operationsDesk) scheduleRunsReported() int {
	desk.t.Helper()
	entries, err := desk.store.ListAudit(auditEntriesRead)
	if err != nil {
		desk.t.Fatal(err)
	}
	reported := 0
	for _, entry := range entries {
		if entry.Action == scheduleRunAction {
			reported++
		}
	}
	return reported
}

func (desk *operationsDesk) missedWindowAlerts() int {
	desk.t.Helper()
	alerts, err := desk.store.ListAlerts(false, alertsRead, 0)
	if err != nil {
		desk.t.Fatal(err)
	}
	missed := 0
	for _, alert := range alerts {
		if alert.Kind == notify.KindMissedSchedule {
			missed++
		}
	}
	return missed
}

// schedulerTickAt is one scheduler tick with the clock at now.
func (desk *operationsDesk) schedulerTickAt(now time.Time) {
	desk.server.fireDueSchedules(now)
	desk.server.handOutOwedWindows(now)
}

// backupsQueuedBetween steps the scheduler's clock from one instant to another,
// a tick at a time, and returns the instant of every tick that queued a backup of
// the container, once per backup.
func (desk *operationsDesk) backupsQueuedBetween(from, until time.Time, containerID string) []time.Time {
	desk.t.Helper()
	queuedAt := []time.Time{}
	known := desk.queuedBackupsOf(containerID)
	for now := from; !now.After(until); now = now.Add(schedulerTickEvery) {
		desk.schedulerTickAt(now)
		queued := desk.queuedBackupsOf(containerID)
		for ; known < queued; known++ {
			queuedAt = append(queuedAt, now)
		}
	}
	return queuedAt
}

// backupsStartedBetween is backupsQueuedBetween for a schedule whose backups are
// over well before its next window, as a daily one's are: whatever a tick queued
// has left the queue by the next tick. A schedule queues no second backup of a
// container while its last one waits (SO-5), so a journey that counts a schedule's
// windows over several days cannot leave them waiting. The dispatcher is not
// started in a journey, so the journey takes the backup off the queue itself.
func (desk *operationsDesk) backupsStartedBetween(from, until time.Time, containerID string) []time.Time {
	desk.t.Helper()
	startedAt := []time.Time{}
	for now := from; !now.After(until); now = now.Add(schedulerTickEvery) {
		desk.schedulerTickAt(now)
		for range desk.takeOffTheQueue(containerID) {
			startedAt = append(startedAt, now)
		}
	}
	return startedAt
}

// takeOffTheQueue takes every waiting backup of a container off the queue and out
// of the catalog, and returns how many there were.
func (desk *operationsDesk) takeOffTheQueue(containerID string) int {
	desk.t.Helper()
	rows, err := desk.store.ListQueuedJobs()
	if err != nil {
		desk.t.Fatal(err)
	}
	taken := 0
	for _, row := range rows {
		var options backup.Options
		if err := json.Unmarshal([]byte(row.OptsJSON), &options); err != nil {
			desk.t.Fatal(err)
		}
		if options.ContainerID != containerID {
			continue
		}
		if !desk.server.cancelBackup(row.ID) {
			desk.t.Fatalf("the waiting backup %s could not be taken off the queue", row.ID)
		}
		taken++
	}
	return taken
}

// mustHoldNothing checks that no claim outlives a journey: no lock on a stack or a
// container, no run counted as under way, no restore registered, no log stream
// subscribed, and no window that still owes a target.
func (desk *operationsDesk) mustHoldNothing() {
	desk.t.Helper()
	server := desk.server
	waitUntil(desk.t, "the log streams to be let go", func() bool { return desk.logStreamsOpen() == 0 })
	server.locks.mu.Lock()
	restoring, backingUp, containers := len(server.locks.restoring), len(server.locks.backups), len(server.locks.containers)
	server.locks.mu.Unlock()
	if restoring+backingUp+containers > 0 {
		desk.t.Errorf("locks are still held: %d restore(s), %d stack(s) being backed up, %d container(s)", restoring, backingUp, containers)
	}
	server.life.mu.Lock()
	underWay := server.life.active
	server.life.mu.Unlock()
	if underWay != 0 {
		desk.t.Errorf("%d piece(s) of owned work are still counted as under way", underWay)
	}
	if outside := server.outsideQueueRuns.Load(); outside != 0 {
		desk.t.Errorf("%d run(s) outside the queue are still counted", outside)
	}
	if running := server.runningRestores(); len(running) != 0 {
		desk.t.Errorf("%d restore(s) are still registered", len(running))
	}
	owing, err := desk.store.OwedScheduleOccurrences()
	if err != nil {
		desk.t.Fatal(err)
	}
	if len(owing) != 0 {
		desk.t.Errorf("%d fired window(s) still owe a target", len(owing))
	}
}

func (desk *operationsDesk) logStreamsOpen() int {
	desk.server.bcast.mu.Lock()
	defer desk.server.bcast.mu.Unlock()
	return len(desk.server.bcast.subs)
}

// browserProfile is one signed-in browser: its tabs share the session.
type browserProfile struct {
	desk    *operationsDesk
	cookies http.CookieJar
	csrf    string
}

// browserTab is one tab: its own connections, the profile's cookies.
type browserTab struct {
	profile *browserProfile
	client  *http.Client
}

func (desk *operationsDesk) signIn() *browserProfile {
	desk.t.Helper()
	cookies, err := cookiejar.New(nil)
	if err != nil {
		desk.t.Fatal(err)
	}
	profile := &browserProfile{desk: desk, cookies: cookies}
	status, answer := profile.openTab().send(http.MethodPost, loginPath, map[string]string{"username": journeyAdmin, "password": journeyPassword})
	if status != http.StatusOK {
		desk.t.Fatalf("signing in answered %d: %s", status, answer)
	}
	var signedIn struct {
		CSRF string `json:"csrf"`
	}
	desk.decode(answer, &signedIn)
	profile.csrf = signedIn.CSRF
	return profile
}

func (profile *browserProfile) openTab() *browserTab {
	connections := &http.Transport{}
	profile.desk.t.Cleanup(connections.CloseIdleConnections)
	return &browserTab{profile: profile, client: &http.Client{Jar: profile.cookies, Transport: connections, Timeout: tabGivesUpAfter}}
}

func (desk *operationsDesk) decode(answer []byte, into any) {
	desk.t.Helper()
	if err := json.Unmarshal(answer, into); err != nil {
		desk.t.Fatalf("an answer could not be read (%v): %s", err, answer)
	}
}

func (tab *browserTab) request(ctx context.Context, method, path string, body any) *http.Request {
	t := tab.profile.desk.t
	t.Helper()
	encoded := []byte{}
	if body != nil {
		var err error
		if encoded, err = json.Marshal(body); err != nil {
			t.Fatal(err)
		}
	}
	request, err := http.NewRequestWithContext(ctx, method, tab.profile.desk.address+path, bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(csrfHeader, tab.profile.csrf)
	return request
}

func (tab *browserTab) send(method, path string, body any) (status int, answer []byte) {
	t := tab.profile.desk.t
	t.Helper()
	response, err := tab.client.Do(tab.request(context.Background(), method, path, body))
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	answer, err = io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("%s %s: reading the answer: %v", method, path, err)
	}
	return response.StatusCode, answer
}

// sendAndLoseTheAnswer is a request the server acts on and answers, whose answer
// never reaches the tab.
func (tab *browserTab) sendAndLoseTheAnswer(method, path string, body any) {
	t := tab.profile.desk.t
	t.Helper()
	losing := &http.Client{Jar: tab.client.Jar, Transport: answerLost{carried: tab.client.Transport}, Timeout: tabGivesUpAfter}
	response, err := losing.Do(tab.request(context.Background(), method, path, body))
	if err == nil {
		_ = response.Body.Close()
		t.Fatalf("%s %s: the answer arrived although it was to be lost", method, path)
	}
	if !errors.Is(err, errAnswerLost) {
		t.Fatalf("%s %s: %v", method, path, err)
	}
}

func (tab *browserTab) mustAnswerPromptly(method, path string, body any) (status int, answer []byte) {
	t := tab.profile.desk.t
	t.Helper()
	asked := time.Now()
	status, answer = tab.send(method, path, body)
	if took := time.Since(asked); took > promptAnswer {
		t.Errorf("%s %s took %s to answer, want under %s", method, path, took.Round(time.Millisecond), promptAnswer)
	}
	return status, answer
}

func (tab *browserTab) schedules() []scheduleView {
	t := tab.profile.desk.t
	t.Helper()
	status, answer := tab.send(http.MethodGet, schedulesPath, nil)
	if status != http.StatusOK {
		t.Fatalf("listing the schedules answered %d: %s", status, answer)
	}
	listed := []scheduleView{}
	tab.profile.desk.decode(answer, &listed)
	return listed
}

func (tab *browserTab) saveNewSchedule(schedule Schedule) scheduleView {
	t := tab.profile.desk.t
	t.Helper()
	status, answer := tab.send(http.MethodPost, schedulesPath, schedule)
	if status != http.StatusOK {
		t.Fatalf("saving a new schedule answered %d: %s", status, answer)
	}
	var saved scheduleView
	tab.profile.desk.decode(answer, &saved)
	return saved
}

// saveSchedule writes back a schedule the tab has listed and then changed, the
// way the page does: with the revision it was listed at.
func (tab *browserTab) saveSchedule(listed scheduleView) (status int) {
	status, _ = tab.send(http.MethodPut, schedulesPath+"/"+listed.ID, scheduleSave{Schedule: listed.Schedule, Revision: listed.Revision})
	return status
}

// draft is a schedule the operator has added on the page and not saved yet. The
// page gives a draft the id it is to be saved under when it is added, and sends
// that id with every save of it.
func (tab *browserTab) draft(schedule Schedule) Schedule {
	schedule.ID = randToken()[:scheduleIDLength]
	return schedule
}

// logStream is one open /api/logs/stream.
type logStream struct {
	lines chan string
	drop  context.CancelFunc
}

func (tab *browserTab) openLogStream() *logStream {
	t := tab.profile.desk.t
	t.Helper()
	ctx, drop := context.WithCancel(context.Background())
	streaming := &http.Client{Jar: tab.client.Jar, Transport: tab.client.Transport}
	response, err := streaming.Do(tab.request(ctx, http.MethodGet, logStreamPath, nil))
	if err != nil {
		drop()
		t.Fatalf("opening the log stream: %v", err)
	}
	stream := &logStream{lines: make(chan string, auditEntriesRead), drop: drop}
	go stream.read(response.Body)
	t.Cleanup(drop)
	return stream
}

func (stream *logStream) read(body io.ReadCloser) {
	defer body.Close()
	defer close(stream.lines)
	scanner := bufio.NewScanner(body)
	for scanner.Scan() {
		select {
		case stream.lines <- scanner.Text():
		default:
		}
	}
}

// mustCarry waits for the stream to carry a line that holds the text.
func (stream *logStream) mustCarry(t *testing.T, text string) {
	t.Helper()
	deadline := time.After(promptAnswer)
	for {
		select {
		case line, open := <-stream.lines:
			if !open {
				t.Fatalf("the log stream ended before it carried %q", text)
			}
			if strings.Contains(line, text) {
				return
			}
		case <-deadline:
			t.Fatalf("the log stream never carried %q", text)
		}
	}
}

// carriedSoFar is every line the stream has delivered and that has not been read.
func (stream *logStream) carriedSoFar() string {
	carried := []string{}
	for {
		select {
		case line := <-stream.lines:
			carried = append(carried, line)
		default:
			return strings.Join(carried, "\n")
		}
	}
}

func dailySchedule(timeOfDay string, targets ...ScheduleTarget) Schedule {
	return Schedule{Name: journeyScheduleName, Enabled: true, Kind: "daily", Time: timeOfDay, Targets: targets}
}

func hourlySchedule(targets ...ScheduleTarget) Schedule {
	return Schedule{Name: journeyScheduleName, Enabled: true, Kind: "custom", Cron: hourlyCron, Targets: targets}
}

func webOnTheFirstNode() ScheduleTarget {
	return ScheduleTarget{NodeID: journeyFirstNode, ContainerName: webContainer.name}
}

// clockChange is one change of the wall clock in the zone the server runs in.
type clockChange struct {
	// firstInstantAfter is the first instant on the new offset.
	firstInstantAfter time.Time
	// shift is positive when the clocks go forward.
	shift time.Duration
}

func (change clockChange) forward() bool { return change.shift > 0 }

func (change clockChange) String() string {
	direction := "back"
	if change.forward() {
		direction = "forward"
	}
	return fmt.Sprintf("the clocks go %s %s, to %s", direction, change.shift.Abs(), change.firstInstantAfter.Format(changeLayout))
}

// timeOfDayInsideIt is a time of day in the stretch the change affects: one the
// wall clock never shows when the clocks go forward, and shows twice when they go
// back.
func (change clockChange) timeOfDayInsideIt() string {
	half := change.shift.Abs() / 2
	if !change.forward() {
		return change.firstInstantAfter.Add(half).Format(scheduleTimeLayout)
	}
	shown := change.firstInstantAfter
	wallClock := time.Date(shown.Year(), shown.Month(), shown.Day(), shown.Hour(), shown.Minute(), 0, 0, time.UTC)
	return wallClock.Add(-half).Format(scheduleTimeLayout)
}

func (change clockChange) timeOfDayAwayFromIt() string {
	return change.firstInstantAfter.Add(awayFromTheChange).Format(scheduleTimeLayout)
}

func (change clockChange) noonDaysFromIt(days int) time.Time {
	day := change.firstInstantAfter
	return time.Date(day.Year(), day.Month(), day.Day()+days, noonHour, 0, 0, 0, day.Location())
}

// wholeDays are the calendar days that lie wholly inside a journey around the change.
func (change clockChange) wholeDays() []string {
	days := []string{}
	for offset := -wholeDaysEitherSide; offset <= wholeDaysEitherSide; offset++ {
		days = append(days, change.noonDaysFromIt(offset).Format(calendarDayLayout))
	}
	return days
}

// clockChangesOfTheServersZone finds the clock changes of the zone this process
// runs in, which is the zone a schedule's time of day is read in.
func clockChangesOfTheServersZone(t *testing.T) []clockChange {
	t.Helper()
	requireOperationsJourneys(t)
	changes := clockChangesOf(time.Local, clockChangeYear)
	if len(changes) == 0 {
		t.Skipf("the zone this runs in (%s) has no clock change in %d: run it under a zone that has, such as TZ=America/New_York", time.Local, clockChangeYear)
	}
	return changes
}

// runsPerDay counts, per calendar day, the instants something ran at.
func runsPerDay(ranAt []time.Time) map[string][]string {
	perDay := map[string][]string{}
	for _, instant := range ranAt {
		day := instant.Format(calendarDayLayout)
		perDay[day] = append(perDay[day], instant.Format(changeLayout))
	}
	return perDay
}

// mustHaveRunOnceOnEachDay fails for every whole day around the change on which
// something did not run exactly once.
func mustHaveRunOnceOnEachDay(t *testing.T, what string, change clockChange, ranAt []time.Time) {
	t.Helper()
	perDay := runsPerDay(ranAt)
	for _, day := range change.wholeDays() {
		if ran := perDay[day]; len(ran) != 1 {
			t.Errorf("%s ran %d time(s) on %s %v, want once (%s)", what, len(ran), day, ran, change)
		}
	}
}

// A schedule's time of day is read in the server's zone. On the day the clocks go
// forward the wall clock never shows a time inside the hour that is skipped, and
// on the day they go back it shows a time inside the repeated hour twice.
func TestJourneyADailyScheduleInsideAChangedHourRunsOnceOnEveryDay(t *testing.T) {
	for _, change := range clockChangesOfTheServersZone(t) {
		t.Run(change.String(), func(t *testing.T) {
			desk := openOperationsDesk(t)
			desk.addNode(journeyFirstNode, false, webContainer)
			timeOfDay := change.timeOfDayInsideIt()
			saved := desk.signIn().openTab().saveNewSchedule(dailySchedule(timeOfDay, webOnTheFirstNode()))

			queuedAt := desk.backupsStartedBetween(change.noonDaysFromIt(-daysAroundAChange), change.noonDaysFromIt(daysAroundAChange), webContainer.id)

			mustHaveRunOnceOnEachDay(t, fmt.Sprintf("a daily schedule at %s", timeOfDay), change, queuedAt)
			dayBefore := change.noonDaysFromIt(-1)
			t.Logf("at %s the schedule names %s as its next run; %d missed-window alert(s) were raised in the journey",
				dayBefore.Format(changeLayout), saved.Schedule.nextRun(dayBefore).Format(changeLayout), desk.missedWindowAlerts())
			desk.mustHoldNothing()
		})
	}
}

// The control for the journey above: the same days, with a time of day that the
// change does not touch.
func TestJourneyADailyScheduleAwayFromAChangedHourRunsOnceOnEveryDay(t *testing.T) {
	for _, change := range clockChangesOfTheServersZone(t) {
		t.Run(change.String(), func(t *testing.T) {
			desk := openOperationsDesk(t)
			desk.addNode(journeyFirstNode, false, webContainer)
			timeOfDay := change.timeOfDayAwayFromIt()
			desk.signIn().openTab().saveNewSchedule(dailySchedule(timeOfDay, webOnTheFirstNode()))

			queuedAt := desk.backupsStartedBetween(change.noonDaysFromIt(-daysAroundAChange), change.noonDaysFromIt(daysAroundAChange), webContainer.id)

			mustHaveRunOnceOnEachDay(t, fmt.Sprintf("a daily schedule at %s", timeOfDay), change, queuedAt)
			if missed := desk.missedWindowAlerts(); missed != 0 {
				t.Errorf("%d missed-window alert(s) were raised although DockBack never stopped", missed)
			}
			desk.mustHoldNothing()
		})
	}
}

// The scheduled retention prune decides with the same function as a backup
// schedule, on a baseline of its own.
func TestJourneyAScheduledPruneInsideAChangedHourRunsOnceOnEveryDay(t *testing.T) {
	for _, change := range clockChangesOfTheServersZone(t) {
		t.Run(change.String(), func(t *testing.T) {
			timeOfDay := change.timeOfDayInsideIt()
			prune := Schedule{Enabled: true, Kind: "daily", Time: timeOfDay}
			ranAt := []time.Time{}
			lastRun := time.Time{}
			until := change.noonDaysFromIt(daysAroundAChange)
			for now := change.noonDaysFromIt(-daysAroundAChange); !now.After(until); now = now.Add(schedulerTickEvery) {
				fire, baseline := prunePlan(prune, lastRun, now)
				lastRun = baseline
				if fire {
					ranAt = append(ranAt, now)
				}
			}
			mustHaveRunOnceOnEachDay(t, fmt.Sprintf("a daily prune at %s", timeOfDay), change, ranAt)
		})
	}
}

// The daily summary works its time of day out for itself, and is the control for
// what a time inside a changed hour can be made to do.
func TestJourneyTheDailySummaryInsideAChangedHourIsSentOnceOnEveryDay(t *testing.T) {
	for _, change := range clockChangesOfTheServersZone(t) {
		t.Run(change.String(), func(t *testing.T) {
			timeOfDay := change.timeOfDayInsideIt()
			sentAt := []time.Time{}
			lastSent := time.Time{}
			until := change.noonDaysFromIt(daysAroundAChange)
			for now := change.noonDaysFromIt(-daysAroundAChange); !now.After(until); now = now.Add(time.Minute) {
				fire, baseline := digestDue(timeOfDay, lastSent, now)
				lastSent = baseline
				if fire {
					sentAt = append(sentAt, now)
				}
			}
			mustHaveRunOnceOnEachDay(t, fmt.Sprintf("a daily summary at %s", timeOfDay), change, sentAt)
		})
	}
}

// A tab saves a new schedule, the server saves it and answers, and the answer is
// lost. The tab is told the request failed, so the operator saves again.
func TestJourneyAScheduleSavedAgainAfterItsAnswerWasLostIsOneSchedule(t *testing.T) {
	desk := openOperationsDesk(t)
	desk.addNode(journeyFirstNode, false, webContainer)
	tab := desk.signIn().openTab()
	schedule := tab.draft(dailySchedule("03:00", webOnTheFirstNode()))

	tab.sendAndLoseTheAnswer(http.MethodPost, schedulesPath, schedule)
	tab.saveNewSchedule(schedule)

	if saved := tab.schedules(); len(saved) != 1 {
		t.Errorf("the catalog holds %d schedules named %q with the same targets, want 1: every window backs the container up once per copy", len(saved), journeyScheduleName)
	}
	desk.mustHoldNothing()
}

// The same for "Run now": the run started, the answer was lost, and the operator
// asks again.
func TestJourneyARunAskedForAgainAfterItsAnswerWasLostIsOneRun(t *testing.T) {
	desk := openOperationsDesk(t)
	desk.addNode(journeyFirstNode, false, webContainer)
	tab := desk.signIn().openTab()
	saved := tab.saveNewSchedule(dailySchedule("03:00", webOnTheFirstNode()))
	runNow := schedulesPath + "/" + saved.ID + runSuffix

	tab.sendAndLoseTheAnswer(http.MethodPost, runNow, nil)
	waitUntil(t, "the first run to be reported", func() bool { return desk.scheduleRunsReported() == 1 })
	if status, answer := tab.send(http.MethodPost, runNow, nil); status != http.StatusAccepted {
		t.Fatalf("asking for the run again answered %d: %s", status, answer)
	}
	waitUntil(t, "the second request to be dealt with", func() bool {
		return desk.scheduleRunsReported() == 2 || desk.queuedBackupsOf(webContainer.id) > 1
	})

	if queued := desk.queuedBackupsOf(webContainer.id); queued != 1 {
		t.Errorf("%d backups of the container are queued, want 1", queued)
	}
	desk.mustHoldNothing()
}

// The control: "Back up now" asked for again while the first is still waiting is
// the same backup.
func TestJourneyABackupAskedForAgainAfterItsAnswerWasLostIsOneBackup(t *testing.T) {
	desk := openOperationsDesk(t)
	desk.addNode(journeyFirstNode, false, webContainer)
	tab := desk.signIn().openTab()
	backupNow := map[string]string{"node_id": journeyFirstNode, "container_id": webContainer.id}

	tab.sendAndLoseTheAnswer(http.MethodPost, backupsPath, backupNow)
	status, answer := tab.send(http.MethodPost, backupsPath, backupNow)

	if status != http.StatusAccepted {
		t.Fatalf("asking for the backup again answered %d: %s", status, answer)
	}
	if queued := desk.queuedBackupsOf(webContainer.id); queued != 1 {
		t.Errorf("%d backups of the container are queued, want 1 (the second request was answered %s)", queued, answer)
	}
	desk.mustHoldNothing()
}

// Two tabs have the same schedule open. One changes its time and saves; the other,
// still showing what it loaded, changes its name and saves.
func TestJourneyAScheduleEditedInTwoTabsKeepsBothEdits(t *testing.T) {
	desk := openOperationsDesk(t)
	desk.addNode(journeyFirstNode, false, webContainer)
	profile := desk.signIn()
	firstTab, secondTab := profile.openTab(), profile.openTab()
	firstTab.saveNewSchedule(dailySchedule("03:00", webOnTheFirstNode()))
	inFirstTab, inSecondTab := firstTab.schedules()[0], secondTab.schedules()[0]

	inFirstTab.Time = "04:00"
	if status := firstTab.saveSchedule(inFirstTab); status != http.StatusOK {
		t.Fatalf("the first tab's save answered %d", status)
	}
	inSecondTab.Name = journeyScheduleName + ", renamed"
	secondSave := secondTab.saveSchedule(inSecondTab)

	kept := firstTab.schedules()[0].Schedule
	refused := secondSave == http.StatusConflict || secondSave == http.StatusPreconditionFailed
	if !refused && kept.Time != inFirstTab.Time {
		t.Errorf("the second tab's save answered %d and the schedule now runs at %s: the first tab's change to %s is gone, and neither tab was told", secondSave, kept.Time, inFirstTab.Time)
	}

	// The tab that was refused shows the schedule as it now is, and the operator
	// makes the change again.
	reloaded := secondTab.schedules()[0]
	reloaded.Name = inSecondTab.Name
	if status := secondTab.saveSchedule(reloaded); status != http.StatusOK {
		t.Fatalf("the second tab's save, made again from what it reloaded, answered %d", status)
	}
	if both := firstTab.schedules()[0]; both.Time != inFirstTab.Time || both.Name != inSecondTab.Name {
		t.Errorf("the schedule is %q at %s, want both tabs' changes: %q at %s", both.Name, both.Time, inSecondTab.Name, inFirstTab.Time)
	}
	desk.mustHoldNothing()
}

// An hourly schedule whose backup has not started by the time its next window
// fires: the slots are taken, or the one before it is still running.
func TestJourneyAWindowThatFiresWhileItsLastBackupStillWaitsQueuesNoSecond(t *testing.T) {
	desk := openOperationsDesk(t)
	desk.addNode(journeyFirstNode, false, webContainer)
	desk.signIn().openTab().saveNewSchedule(hourlySchedule(webOnTheFirstNode()))
	began := time.Now().Truncate(time.Hour)

	queuedAt := desk.backupsQueuedBetween(began, began.Add(hoursOfHourlyRuns*time.Hour), webContainer.id)

	if len(queuedAt) != 1 {
		t.Errorf("%d backups of one container are waiting after %d hourly windows with none of them started, want 1: a schedule whose backups outlast its interval queues without limit", len(queuedAt), hoursOfHourlyRuns)
	}
	desk.mustHoldNothing()
}

// Two schedules that fire in the same tick for one container: its two backups
// must never run together.
func TestJourneyTwoBackupsOfOneContainerNeverRunTogether(t *testing.T) {
	desk := openOperationsDesk(t)
	desk.addNode(journeyFirstNode, false, webContainer)
	tab := desk.signIn().openTab()
	tab.saveNewSchedule(hourlySchedule(webOnTheFirstNode()))
	tab.saveNewSchedule(hourlySchedule(webOnTheFirstNode()))
	began := time.Now().Truncate(time.Hour)
	desk.backupsQueuedBetween(began, began.Add(time.Hour), webContainer.id)
	if queued := desk.queuedBackupsOf(webContainer.id); queued != 2 {
		t.Fatalf("%d backups are queued for two schedules that fired together, want 2", queued)
	}

	desk.server.backupSem.acquire()
	first, firstSlot, _ := desk.server.takeEligible()
	if first == nil {
		t.Fatal("neither backup could be started")
	}
	if second, _, _ := desk.server.takeEligible(); second != nil {
		t.Errorf("the second backup of the container was started while the first holds it")
	}
	desk.server.runQueued(first, firstSlot)
	desk.server.backupSem.acquire()
	second, secondSlot, _ := desk.server.takeEligible()
	if second == nil {
		t.Fatal("the second backup could not be started once the first was over")
	}
	desk.server.runQueued(second, secondSlot)

	desk.mustHoldNothing()
}

func (desk *operationsDesk) nodeIsReachable(tab *browserTab, id string) bool {
	desk.t.Helper()
	status, answer := tab.mustAnswerPromptly(http.MethodGet, nodesPath, nil)
	if status != http.StatusOK {
		desk.t.Fatalf("listing the nodes answered %d: %s", status, answer)
	}
	listed := []struct {
		ID        string `json:"id"`
		Reachable bool   `json:"reachable"`
	}{}
	desk.decode(answer, &listed)
	at := slices.IndexFunc(listed, func(node struct {
		ID        string `json:"id"`
		Reachable bool   `json:"reachable"`
	}) bool {
		return node.ID == id
	})
	if at < 0 {
		desk.t.Fatalf("node %s is not listed", id)
	}
	return listed[at].Reachable
}

// One node accepts connections and stops answering, another is reached over SSH
// and its server never speaks. A window that covers a stalled node and a healthy
// one fires, both tabs carry on working, and the node is asked again once it
// answers.
func TestJourneyANodeThatStopsAnsweringHoldsNothingUp(t *testing.T) {
	desk := openOperationsDesk(t)
	desk.addNode(journeyFirstNode, false, webContainer)
	stalled := desk.addNode(journeySecondNode, true, dbContainer)
	silent := desk.addNodeBehindASilentServer(journeySilentNode)
	profile := desk.signIn()
	firstTab, secondTab := profile.openTab(), profile.openTab()
	firstTab.saveNewSchedule(hourlySchedule(ScheduleTarget{NodeID: journeySecondNode}, ScheduleTarget{NodeID: journeyFirstNode}))
	began := time.Now().Truncate(time.Hour)
	desk.schedulerTickAt(began)

	windowHandedOut := make(chan time.Duration, 1)
	go func() {
		started := time.Now()
		desk.schedulerTickAt(began.Add(time.Hour))
		windowHandedOut <- time.Since(started)
	}()
	nodesAsked := make(chan time.Duration, 2)
	for _, id := range []string{journeySecondNode, journeySilentNode} {
		go func() {
			started := time.Now()
			desk.server.refreshNodeImpl(id, false)
			nodesAsked <- time.Since(started)
		}()
	}
	waitUntil(t, "the stalled node to be asked", func() bool { return stalled.waiting.Load() > 0 })

	firstTab.mustAnswerPromptly(http.MethodGet, schedulesPath, nil)
	secondTab.mustAnswerPromptly(http.MethodGet, nodesPath, nil)
	backupNow := map[string]string{"node_id": journeyFirstNode, "container_id": webContainer.id}
	if status, answer := secondTab.mustAnswerPromptly(http.MethodPost, backupsPath, backupNow); status != http.StatusAccepted {
		t.Errorf("a backup on the healthy node, asked for while another node stalls, answered %d: %s", status, answer)
	}

	if took := <-windowHandedOut; took > listGivesUpWithin {
		t.Errorf("the tick spent %s on a window that covers a stalled node, want under %s", took.Round(time.Second), listGivesUpWithin)
	}
	for range 2 {
		if took := <-nodesAsked; took > listGivesUpWithin {
			t.Errorf("asking a node that does not answer took %s, want under %s", took.Round(time.Second), listGivesUpWithin)
		}
	}
	if queued := desk.queuedBackupsOf(webContainer.id); queued != 2 {
		t.Errorf("%d backups of the healthy node's container are queued, want 2: the window's and the one a tab asked for", queued)
	}
	if desk.nodeIsReachable(firstTab, journeySecondNode) {
		t.Errorf("the node that stopped answering is still shown as reachable")
	}
	if desk.nodeIsReachable(secondTab, journeySilentNode) {
		t.Errorf("the node whose server never speaks is shown as reachable")
	}
	if waiting := stalled.waiting.Load(); waiting != 0 {
		t.Errorf("DockBack still has %d request(s) open on the stalled node after giving up on it", waiting)
	}
	waitUntilWithin(t, silentConnectLetGoWithin, "the connection to the silent server to be let go", func() bool { return silent.open.Load() == 0 })

	stalled.answerAgain()
	waitUntilWithin(t, backOffIsOverWithin, "the node to be out of its back-off", func() bool {
		backedOff, _ := desk.server.reg.Backoff(journeySecondNode)
		return !backedOff
	})
	desk.server.refreshNodeImpl(journeySecondNode, false)
	if !desk.nodeIsReachable(firstTab, journeySecondNode) {
		t.Errorf("the node answers again and is still shown as unreachable")
	}
	desk.mustHoldNothing()
}

func waitUntilWithin(t *testing.T, limit time.Duration, what string, reached func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !reached() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", limit, what)
		}
		time.Sleep(settlePollEvery)
	}
}

// Both tabs follow the log stream and lose their connection, several times over.
// A restore ends while neither is listening. Nothing of a dropped stream may stay
// behind, and a tab that comes back must be able to learn how the restore ended.
func TestJourneyALogStreamThatDropsLeavesNothingBehindAndCanCatchUp(t *testing.T) {
	desk := openOperationsDesk(t)
	profile := desk.signIn()
	firstTab, secondTab := profile.openTab(), profile.openTab()
	desk.server.logSink(journeyRestoreRun, "INFO", "Restore started")

	for range streamsOpenedPerGo {
		first, second := firstTab.openLogStream(), secondTab.openLogStream()
		first.mustCarry(t, "Restore started")
		second.mustCarry(t, "Restore started")
		if open := desk.logStreamsOpen(); open != 2 {
			t.Fatalf("%d log streams are subscribed with two tabs listening, want 2", open)
		}
		first.drop()
		second.drop()
		waitUntil(t, "both dropped streams to be let go", func() bool { return desk.logStreamsOpen() == 0 })
	}

	_, finish, began := desk.server.beginRestoreRun(context.Background(), journeyRestoreRun, "journey", journeyFirstNode, time.Minute, "")
	if !began {
		t.Fatal("the restore run could not be begun")
	}
	desk.server.restoreOutcome(journeyRestoreRun, nil, journeyRestoreDone)
	finish()

	back := firstTab.openLogStream()
	back.mustCarry(t, journeyRestoreDone)
	if strings.Contains(back.carriedSoFar(), runDoneEventName) {
		t.Errorf("the stream replayed %s to a tab that connected after it: the tab is meant to ask for the outcome", runDoneEventName)
	}
	status, answer := secondTab.mustAnswerPromptly(http.MethodGet, restoresPath+"/"+journeyRestoreRun+statusSuffix, nil)
	var recorded store.RestoreExecution
	desk.decode(answer, &recorded)
	if status != http.StatusOK || recorded.Outcome != runOutcomeOK {
		t.Errorf("a tab that was away asked how the restore ended and was answered %d %q, want %d %q", status, recorded.Outcome, http.StatusOK, runOutcomeOK)
	}
	back.drop()
	desk.mustHoldNothing()
}
