package backup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

const (
	priorStart = "2026-11-01T10:00:00Z"
	laterStart = "2026-11-02T10:00:00Z"
)

// This decision starts and unpauses other people's containers.
func TestDecideHoldRecovery(t *testing.T) {
	now := time.Now()
	intentAt := now.Add(-time.Hour)
	stopRow := func(state string) store.WorkloadHold {
		return store.WorkloadHold{Kind: holdKindStop, State: state, PriorStartedAt: priorStart, CreatedAt: intentAt.Unix()}
	}
	pauseRow := store.WorkloadHold{Kind: holdKindPause, State: holdStateAcquired, PriorStartedAt: priorStart, CreatedAt: intentAt.Unix()}
	pauseIntent := store.WorkloadHold{Kind: holdKindPause, State: holdStateIntent, PriorStartedAt: priorStart, CreatedAt: intentAt.Unix()}
	stopped := func(startedAt string, finishedAt time.Time) holdObservation {
		return holdObservation{exists: true, startedAt: startedAt, finishedAt: finishedAt}
	}

	cases := []struct {
		name string
		row  store.WorkloadHold
		seen holdObservation
		want holdAction
	}{
		{"a container that is gone has nothing to undo", pauseRow, holdObservation{}, holdClear},
		{"paused under our pause: release", pauseRow, holdObservation{exists: true, paused: true, startedAt: priorStart}, holdRelease},
		{"a pause intent the daemon carried out: release", pauseIntent, holdObservation{exists: true, paused: true, startedAt: priorStart}, holdRelease},
		{"a pause intent never carried out: nothing to do", pauseIntent, holdObservation{exists: true, running: true, startedAt: priorStart}, holdClear},
		// A pause does not survive a restart: one found on a later run of the
		// container is somebody else's, and stays.
		{"our pause, restarted and paused since: an operator's pause", pauseRow, holdObservation{exists: true, paused: true, startedAt: laterStart}, holdClear},
		{"a pause intent, restarted and paused since: an operator's pause", pauseIntent, holdObservation{exists: true, paused: true, startedAt: laterStart}, holdClear},
		{"a pause recorded without a start time: cannot be proved ours", store.WorkloadHold{Kind: holdKindPause, State: holdStateAcquired}, holdObservation{exists: true, paused: true, startedAt: priorStart}, holdReport},
		{"a paused container that reports no start time: cannot be proved ours", pauseRow, holdObservation{exists: true, paused: true}, holdReport},
		{"our pause, restarted and running: nothing to do", pauseRow, holdObservation{exists: true, running: true, startedAt: laterStart}, holdClear},
		{"our stop, not run since: start it", stopRow(holdStateAcquired), stopped(priorStart, intentAt), holdRelease},
		{"already running again: nothing to do", stopRow(holdStateAcquired), holdObservation{exists: true, running: true, startedAt: laterStart}, holdClear},
		// It ran again after us, so this stop is somebody else's, and stays.
		{"restarted and stopped since: an operator's stop", stopRow(holdStateAcquired), stopped(laterStart, now), holdClear},
		{"a stop intent with the exit where it belongs: ours", stopRow(holdStateIntent), stopped(priorStart, intentAt.Add(10*time.Second)), holdRelease},
		{"a stop intent with the exit long after: cannot be proved ours", stopRow(holdStateIntent), stopped(priorStart, intentAt.Add(30*time.Minute)), holdReport},
		{"a stop intent never carried out: nothing to do", stopRow(holdStateIntent), holdObservation{exists: true, running: true, startedAt: priorStart}, holdClear},
		// Half-written data must not be started by anybody but the operator.
		{"an interrupted restore is only ever reported", store.WorkloadHold{Kind: holdKindRestore}, stopped(priorStart, intentAt), holdReport},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := decideHoldRecovery(tc.row, tc.seen); got != tc.want {
				t.Errorf("got %d, want %d", got, tc.want)
			}
		})
	}
}

// fakeContainers is a daemon holding the given containers' states; the only
// mutations it accepts are the two a reconcile may make.
type fakeContainers struct {
	states map[string]map[string]any
	calls  []string
	refuse map[string]bool // verbs the daemon answers with an error
	// unreachable is a node that answers nothing useful, as a proxy does for a
	// daemon that is down.
	unreachable bool
	// runsHooks lets an exec in a container run, exiting with hookExit. Without it
	// an exec fails outright.
	runsHooks bool
	hookExit  int
	// onPost runs while the daemon is answering a mutation, before it answers.
	onPost func(call string)
}

// operatorStopsFirst has somebody else stop the container after the journal has
// found it running and before this run's stop reaches the daemon.
func (fake *fakeContainers) operatorStopsFirst(id string) {
	fake.onPost = func(call string) {
		if call != "stop "+id {
			return
		}
		fake.states[id]["Running"] = false
		fake.states[id]["FinishedAt"] = time.Now().UTC().Format(time.RFC3339Nano)
	}
}

// A hijacked exec stream that says nothing and ends, which is all a hook needs.
const fakeExecStream = "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n"

func (fake *fakeContainers) serveExec(w http.ResponseWriter, verb string) {
	if verb == "json" {
		_ = json.NewEncoder(w).Encode(map[string]any{"ExitCode": fake.hookExit})
		return
	}
	conn, stream, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = stream.WriteString(fakeExecStream)
	_ = stream.Flush()
}

func holdEngine(t *testing.T, states map[string]map[string]any) (*Engine, *fakeContainers, *[]string) {
	t.Helper()
	fake := &fakeContainers{states: states}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", "1.44")
		w.Header().Set("Content-Type", "application/json")
		if fake.unreachable {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"message":"the daemon is not answering"}`))
			return
		}
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) < 3 {
			return
		}
		id, verb := parts[len(parts)-2], parts[len(parts)-1]
		if parts[len(parts)-3] == "exec" {
			fake.serveExec(w, verb)
			return
		}
		if parts[len(parts)-3] != "containers" {
			return
		}
		if r.Method == http.MethodPost {
			fake.calls = append(fake.calls, verb+" "+id)
			if fake.onPost != nil {
				fake.onPost(verb + " " + id)
			}
			if fake.refuse[verb] {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"message":"forbidden by proxy"}`))
				return
			}
			if verb == "exec" && fake.runsHooks {
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]string{"Id": "exec-" + id})
				return
			}
			if state, ok := fake.states[id]; ok && verb == "unpause" {
				state["Paused"], state["Running"] = false, true
			}
			// A daemon has nothing to stop in a container that is not running, and
			// says so with a status the Docker client reports as success.
			if state, ok := fake.states[id]; ok && verb == "stop" && state["Running"] == false {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		state, ok := fake.states[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"no such container"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Name": "/" + id, "State": state})
	}))
	t.Cleanup(srv.Close)
	reg := dockercli.NewRegistry()
	reg.Set(dockercli.NodeConn{ID: "n1", Transport: dockercli.TransportTCPProxy, Address: "tcp://" + srv.Listener.Addr().String()})
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	alerts := &[]string{}
	return &Engine{Store: st, Reg: reg, Log: func(string, string, string) {},
		Notify: func(_, title, _ string) { *alerts = append(*alerts, title) }}, fake, alerts
}

func listHolds(t *testing.T, e *Engine) []store.WorkloadHold {
	t.Helper()
	rows, err := e.Store.ListWorkloadHolds()
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// afterRestart is the same catalog and nodes in a new process: nothing in memory
// says which rows are in use any more.
func afterRestart(e *Engine) *Engine {
	return &Engine{Store: e.Store, Reg: e.Reg, Log: e.Log, Notify: e.Notify}
}

func addHolds(t *testing.T, e *Engine, rows ...store.WorkloadHold) {
	t.Helper()
	for _, row := range rows {
		if err := e.Store.AddWorkloadHold(row); err != nil {
			t.Fatal(err)
		}
	}
}

func onlyHold(t *testing.T, e *Engine) store.WorkloadHold {
	t.Helper()
	rows := listHolds(t, e)
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want exactly one", rows)
	}
	return rows[0]
}

// The retry loop's clock, some way past any wait it could have set.
func muchLater() time.Time { return time.Now().Add(2 * holdRetryMaxDelay) }

// After SIGKILL: a hold the journal proves is released, its row goes, and doing it
// all again finds nothing more to do. A paused container with no row is left alone.
func TestReconcileReleasesOnlyOwnedHoldsAndIsRepeatable(t *testing.T) {
	e, fake, _ := holdEngine(t, map[string]map[string]any{
		"ours":     {"Running": true, "Paused": true, "StartedAt": priorStart},
		"stopped":  {"Running": false, "StartedAt": priorStart, "FinishedAt": priorStart},
		"operator": {"Running": true, "Paused": true, "StartedAt": priorStart},
	})
	for _, row := range []store.WorkloadHold{
		{ID: "op:ours", NodeID: "n1", ContainerID: "ours", Name: "ours", Kind: holdKindPause, State: holdStateAcquired, PriorStartedAt: priorStart},
		{ID: "op:stopped", NodeID: "n1", ContainerID: "stopped", Name: "stopped", Kind: holdKindStop, State: holdStateAcquired, PriorStartedAt: priorStart},
	} {
		if err := e.Store.AddWorkloadHold(row); err != nil {
			t.Fatal(err)
		}
	}

	e.ReconcileWorkloadHolds(context.Background(), time.Now())

	want := []string{"unpause ours", "start stopped"}
	if !slices.Equal(fake.calls, want) {
		t.Errorf("calls = %v, want %v", fake.calls, want)
	}
	if rows := listHolds(t, e); len(rows) != 0 {
		t.Errorf("settled rows should be gone: %v", rows)
	}
	e.ReconcileWorkloadHolds(context.Background(), muchLater())
	if !slices.Equal(fake.calls, want) {
		t.Errorf("a repeat must do nothing: %v", fake.calls)
	}
}

func TestReconcileKeepsARowItCouldNotReach(t *testing.T) {
	e, fake, _ := holdEngine(t, nil)
	row := store.WorkloadHold{ID: "op:x", NodeID: "not-registered", ContainerID: "x", Kind: holdKindPause, State: holdStateAcquired}
	if err := e.Store.AddWorkloadHold(row); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	e.ReconcileWorkloadHolds(context.Background(), now)

	kept := onlyHold(t, e)
	if kept.Attempts != 1 || kept.Outcome == "" || kept.NeedsOperator {
		t.Errorf("an unreachable node's row must say what was found and wait to be retried: %+v", kept)
	}
	if kept.NextAttemptAt != now.Add(holdRetryFirstDelay).Unix() {
		t.Errorf("next attempt at %d, want one first delay after %d", kept.NextAttemptAt, now.Unix())
	}
	if len(fake.calls) != 0 {
		t.Errorf("calls = %v", fake.calls)
	}
}

// A restart used to erase this. It is explained once, the container is not started,
// and the record stays until somebody who has looked at the application dismisses it.
func TestAnInterruptedRestoreIsReportedAndNotStarted(t *testing.T) {
	e, fake, alerts := holdEngine(t, map[string]map[string]any{"app": {"Running": false, "StartedAt": priorStart}})
	rowID, err := e.journalRestore(&store.Backup{ID: "b1", TargetName: "app"}, "n1", "app")
	if err != nil {
		t.Fatal(err)
	}
	e.noteRestoreSnapshot(rowID, "snap-123456789012")
	e = afterRestart(e)

	e.ReconcileWorkloadHoldsAtStart(context.Background())
	e.ReconcileWorkloadHolds(context.Background(), muchLater())
	afterRestart(e).ReconcileWorkloadHoldsAtStart(context.Background())

	if len(*alerts) != 1 || !strings.Contains((*alerts)[0], "Restore interrupted: app") {
		t.Errorf("alerts = %v, want it said once", *alerts)
	}
	if slices.Contains(fake.calls, "start app") {
		t.Errorf("a half-restored container was started: %v", fake.calls)
	}
	kept := onlyHold(t, e)
	if !kept.NeedsOperator || !strings.Contains(kept.Outcome, short("snap-123456789012")) {
		t.Errorf("the restore must stay on record with its way back: %+v", kept)
	}
	if kept.NodeID != "n1" || kept.ContainerID != "app" || kept.OpID != "b1" {
		t.Errorf("the record must name its node, container and operation: %+v", kept)
	}
}

func TestAFinishedRestoreLeavesNoRow(t *testing.T) {
	e, _, _ := holdEngine(t, nil)
	rowID, err := e.journalRestore(&store.Backup{ID: "b1", TargetName: "app"}, "n1", "app")
	if err != nil {
		t.Fatal(err)
	}
	if len(listHolds(t, e)) != 1 {
		t.Fatal("a running restore should have a row")
	}
	e.clearRestore(rowID)
	if rows := listHolds(t, e); len(rows) != 0 {
		t.Errorf("rows = %v", rows)
	}
}

// A pause the daemon refused because it was never running gets no row at all, and
// a successful release clears the row only once it has happened.
func TestHoldClearsItsRowOnlyAfterRelease(t *testing.T) {
	e, fake, _ := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": false, "StartedAt": priorStart}})
	cli, err := e.Reg.Get("n1")
	if err != nil {
		t.Fatal(err)
	}

	result, err := e.hold(context.Background(), cli, "n1", "app", "op", PausePause, true)

	if err != nil || result.resume == nil || result.achieved != PausePause {
		t.Fatalf("the pause should have taken: %+v %v", result, err)
	}
	rows := listHolds(t, e)
	if len(rows) != 1 || rows[0].State != holdStateAcquired || rows[0].PriorStartedAt != priorStart {
		t.Fatalf("rows = %+v", rows)
	}
	result.resume()
	if rows := listHolds(t, e); len(rows) != 0 {
		t.Errorf("released, so the row should be gone: %+v", rows)
	}
	if !slices.Equal(fake.calls, []string{"pause app", "unpause app"}) {
		t.Errorf("calls = %v", fake.calls)
	}
}

// A canceled context can abandon a stop that is still happening. The run carries on
// without a hold, so it must not leave one behind.
func TestACanceledHoldLeavesNothingBehind(t *testing.T) {
	e, _, _ := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": false, "StartedAt": priorStart}})
	cli, err := e.Reg.Get("n1")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result, herr := e.hold(ctx, cli, "n1", "app", "op", PauseStop, true)

	if herr == nil || result.owned {
		t.Errorf("a canceled stop is not a hold: %+v %v", result, herr)
	}
	if rows := listHolds(t, e); len(rows) != 0 {
		t.Errorf("rows = %+v", rows)
	}
}

// A window left open by a dead process cannot always be closed straight away, and
// one that cannot be closed is not forgotten.
func TestReconcileOfAHookWindow(t *testing.T) {
	row := func(id string) store.WorkloadHold {
		return store.WorkloadHold{ID: "op:hooks:" + id, NodeID: "n1", ContainerID: id, Name: id, Kind: holdKindHooks, State: holdStateAcquired, Detail: "image:1"}
	}
	e, _, alerts := holdEngine(t, map[string]map[string]any{
		"paused":  {"Running": true, "Paused": true},
		"stopped": {"Running": false},
	})
	addHolds(t, e, row("gone"), row("paused"), row("stopped"))

	e.ReconcileWorkloadHolds(context.Background(), time.Now())
	e.ReconcileWorkloadHolds(context.Background(), muchLater())

	kept := map[string]store.WorkloadHold{}
	for _, left := range listHolds(t, e) {
		kept[left.ContainerID] = left
	}
	if len(kept) != 2 {
		t.Fatalf("rows = %+v, want the paused and the stopped one", kept)
	}
	// Cannot exec into a paused container: kept, to try again once it is released.
	if paused := kept["paused"]; paused.NeedsOperator || paused.Attempts != 2 {
		t.Errorf("paused = %+v", paused)
	}
	// Its post-hooks cannot run, and starting it is not DockBack's call.
	if stopped := kept["stopped"]; !stopped.NeedsOperator || stopped.Attempts != 1 {
		t.Errorf("stopped = %+v", stopped)
	}
	if len(*alerts) != 1 || !strings.Contains((*alerts)[0], "stopped") {
		t.Errorf("a stopped container's unrun post-hooks should be reported once: %v", *alerts)
	}
}

// A required hold the daemon refuses is an error with what to do about it, and the
// run does not get to call what follows consistent.
func TestARefusedHoldIsAnError(t *testing.T) {
	for _, tc := range []struct{ pm, verb string }{{PauseStop, "stop"}, {PausePause, "pause"}} {
		e, fake, _ := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": false, "StartedAt": priorStart}})
		fake.refuse = map[string]bool{tc.verb: true}
		cli, err := e.Reg.Get("n1")
		if err != nil {
			t.Fatal(err)
		}

		result, herr := e.hold(context.Background(), cli, "n1", "app", "op", tc.pm, false)

		if herr == nil || !strings.Contains(herr.Error(), "could not "+tc.verb) || !strings.Contains(herr.Error(), "Live copy") {
			t.Errorf("%s: got %v", tc.pm, herr)
		}
		if result.resume != nil {
			t.Errorf("%s: nothing was taken, so nothing is to be released", tc.pm)
		}
		if rows := listHolds(t, e); len(rows) != 0 {
			t.Errorf("%s: rows = %+v", tc.pm, rows)
		}
	}
}

// Somebody else holding it still serves the copy, and is not this run's to undo.
func TestAContainerAlreadyHeldIsNotAFailure(t *testing.T) {
	for state, want := range map[string]string{"paused": QuiesceAlreadyPaused, "stopped": QuiesceAlreadyStopped} {
		e, fake, _ := holdEngine(t, map[string]map[string]any{"app": {"Running": state == "paused", "Paused": state == "paused", "StartedAt": priorStart}})
		fake.refuse = map[string]bool{"pause": true}
		cli, err := e.Reg.Get("n1")
		if err != nil {
			t.Fatal(err)
		}

		result, herr := e.hold(context.Background(), cli, "n1", "app", "op", PausePause, false)

		if herr != nil || result.achieved != want || result.resume != nil {
			t.Errorf("%s: %+v %v", state, result, herr)
		}
	}
}

// Partial cleanup: the copy was taken and the container could not be brought back.
// The row keeps what happened, and the retry loop finishes the job once the node
// lets it.
func TestAFailedReleaseIsAlertedKeptAndTriedAgain(t *testing.T) {
	e, fake, alerts := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": false, "StartedAt": priorStart}})
	cli, err := e.Reg.Get("n1")
	if err != nil {
		t.Fatal(err)
	}
	result, err := e.hold(context.Background(), cli, "n1", "app", "op", PausePause, false)
	if err != nil {
		t.Fatal(err)
	}
	fake.states["app"]["Paused"] = true
	fake.refuse = map[string]bool{"unpause": true}

	result.resume()

	if len(*alerts) != 1 || !strings.Contains((*alerts)[0], "left paused after a backup: app") {
		t.Errorf("alerts = %v", *alerts)
	}
	kept := onlyHold(t, e)
	if kept.Attempts != 1 || !strings.Contains(kept.Outcome, "forbidden by proxy") || kept.NextAttemptAt == 0 || kept.NeedsOperator {
		t.Errorf("the row must keep the outcome and wait for another attempt: %+v", kept)
	}

	e.ReconcileWorkloadHolds(context.Background(), time.Now())
	if got := onlyHold(t, e); got.Attempts != 1 {
		t.Errorf("an attempt was made before it was due: %+v", got)
	}

	fake.refuse = nil
	e.ReconcileWorkloadHolds(context.Background(), muchLater())

	if rows := listHolds(t, e); len(rows) != 0 {
		t.Errorf("released at last, so the row should be gone: %+v", rows)
	}
	if fake.states["app"]["Paused"] != false {
		t.Error("the container is still paused")
	}
}

func TestQuiesceEvidence(t *testing.T) {
	cases := []struct {
		pm, engine          string
		running             bool
		volumes             int
		requested, achieved string
	}{
		{PauseNone, "", true, 1, QuiesceLive, QuiesceLive},
		{PausePause, "postgres", true, 1, PausePause, QuiesceDatabaseDump},
		{PausePause, "", false, 1, PausePause, QuiesceAlreadyStopped},
		{PauseStop, "", true, 0, PauseStop, QuiesceNoVolumes},
	}
	for _, tc := range cases {
		requested, achieved := quiesceEvidence(tc.pm, tc.engine, tc.running, tc.volumes)
		if requested != tc.requested || achieved != tc.achieved {
			t.Errorf("%+v: got %s/%s", tc, requested, achieved)
		}
	}
}

// Failing here is what stops a stack claiming one point in time.
func TestARefusedHoldFailsTheRunAndTheGroupMember(t *testing.T) {
	engine, err := os.ReadFile("engine.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(engine), "if herr != nil {\n\t\t\treturn id, e.fail(b, herr)") {
		t.Error("Run must fail on a refused hold")
	}
	consistent, err := os.ReadFile("consistent.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(consistent), "sc.captureErr = herr") {
		t.Error("a stack member must fail on a refused hold")
	}
}

// DBC-003. A hold nobody wrote down cannot be released by the next start, so the
// container is not touched.
func TestNoContainerIsHeldUnlessTheHoldIsJournaled(t *testing.T) {
	for _, pm := range []string{PausePause, PauseStop} {
		e, fake, _ := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": false, "StartedAt": priorStart}})
		cli, err := e.Reg.Get("n1")
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Store.Close(); err != nil {
			t.Fatal(err)
		}

		result, herr := e.hold(context.Background(), cli, "n1", "app", "op", pm, false)

		if !errors.Is(herr, ErrHoldNotJournaled) || result.owned {
			t.Errorf("%s: a hold that could not be journaled must fail: %+v %v", pm, result, herr)
		}
		if len(fake.calls) != 0 {
			t.Errorf("%s: the container was touched with nothing on record: %v", pm, fake.calls)
		}
	}
}

// A container nobody journaled is not this run's, so this run neither stops it nor
// starts it afterwards.
func TestAStoppedContainerIsNotStoppedAndStartedAgain(t *testing.T) {
	e, fake, _ := holdEngine(t, map[string]map[string]any{"app": {"Running": false, "StartedAt": priorStart}})
	cli, err := e.Reg.Get("n1")
	if err != nil {
		t.Fatal(err)
	}

	result, herr := e.hold(context.Background(), cli, "n1", "app", "op", PauseStop, false)

	if herr != nil || result.achieved != QuiesceAlreadyStopped || result.resume != nil {
		t.Errorf("an operator's stopped container serves the copy and is not ours to start: %+v %v", result, herr)
	}
	if len(fake.calls) != 0 {
		t.Errorf("calls = %v", fake.calls)
	}
}

// DBC-010. The journal found it running and its operator stopped it before this
// run's stop arrived. The daemon then has nothing to stop, which is not this run
// taking a hold, so the container is not started after the copy.
func TestAContainerItsOperatorStoppedFirstIsNotStartedAfterTheCopy(t *testing.T) {
	e, fake, alerts := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": false, "StartedAt": priorStart}})
	fake.operatorStopsFirst("app")
	cli, err := e.Reg.Get("n1")
	if err != nil {
		t.Fatal(err)
	}

	result, herr := e.hold(context.Background(), cli, "n1", "app", "op", PauseStop, false)
	if result.resume != nil {
		result.resume()
	}

	if herr != nil || result.achieved != QuiesceAlreadyStopped || result.owned {
		t.Errorf("a container somebody else stopped serves the copy and is not this run's: %+v %v", result, herr)
	}
	if !slices.Equal(fake.calls, []string{"stop app"}) {
		t.Errorf("calls = %v, want the one stop and no start", fake.calls)
	}
	if rows := listHolds(t, e); len(rows) != 0 {
		t.Errorf("nothing was taken, so nothing stays on record: %+v", rows)
	}
	if len(*alerts) != 0 {
		t.Errorf("alerts = %v", *alerts)
	}
}

// DBC-010. The same container, with DockBack killed during the copy: the journal
// must not hold a row that the next start settles by starting it.
func TestAContainerItsOperatorStoppedFirstIsNotStartedByARestart(t *testing.T) {
	e, fake, _ := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": false, "StartedAt": priorStart}})
	fake.operatorStopsFirst("app")
	cli, err := e.Reg.Get("n1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.hold(context.Background(), cli, "n1", "app", "op", PauseStop, false); err != nil {
		t.Fatal(err)
	}

	afterRestart(e).ReconcileWorkloadHolds(context.Background(), muchLater())

	if !slices.Equal(fake.calls, []string{"stop app"}) {
		t.Errorf("calls = %v, want the one stop and no start", fake.calls)
	}
	if rows := listHolds(t, e); len(rows) != 0 {
		t.Errorf("rows = %+v", rows)
	}
}

// DBC-010. A stack member is held through the same call, so the same answer has to
// come back from it: served by the stop, and not this run's to release.
func TestAStackMemberItsOperatorStoppedFirstIsNotOwned(t *testing.T) {
	e, fake, _ := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": false, "StartedAt": priorStart}})
	fake.operatorStopsFirst("app")
	cli, err := e.Reg.Get("n1")
	if err != nil {
		t.Fatal(err)
	}

	result, herr := e.acquireHold(context.Background(), cli, "n1", "app", "op", PauseStop)

	if herr != nil || result.achieved != QuiesceAlreadyStopped || result.owned {
		t.Errorf("got %+v %v", result, herr)
	}
	if _, claimed := e.holdClaims.Load(holdRowID("op", "app")); claimed {
		t.Error("the row is gone, so nothing is left to claim")
	}
}

// The stop this run made is still this run's: on record while it lasts, and undone
// when the copy is over.
func TestAStopThisRunMadeIsReleasedByThisRun(t *testing.T) {
	e, fake, _ := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": false, "StartedAt": priorStart}})
	cli, err := e.Reg.Get("n1")
	if err != nil {
		t.Fatal(err)
	}

	result, herr := e.hold(context.Background(), cli, "n1", "app", "op", PauseStop, false)

	if herr != nil || result.achieved != PauseStop || !result.owned || result.resume == nil {
		t.Fatalf("the stop should have taken: %+v %v", result, herr)
	}
	if held := onlyHold(t, e); held.State != holdStateAcquired || held.Kind != holdKindStop || held.PriorStartedAt != priorStart {
		t.Fatalf("held = %+v", held)
	}
	result.resume()
	if !slices.Equal(fake.calls, []string{"stop app", "start app"}) {
		t.Errorf("calls = %v", fake.calls)
	}
	if rows := listHolds(t, e); len(rows) != 0 {
		t.Errorf("released, so the row should be gone: %+v", rows)
	}
}

// The original container set aside by the restore can only be put back on a node
// that answers. Reporting once and forgetting loses that for good.
func TestAnInterruptedRestoreOnASilentNodeStaysOnRecord(t *testing.T) {
	e, _, _ := holdEngine(t, nil)
	if _, err := e.journalRestore(&store.Backup{ID: "b1", TargetName: "app"}, "not-registered", "app"); err != nil {
		t.Fatal(err)
	}
	e = afterRestart(e)

	e.ReconcileWorkloadHoldsAtStart(context.Background())

	if rows := listHolds(t, e); len(rows) != 1 {
		t.Errorf("rows = %+v, want the restore still on record", rows)
	}
}

// Unreachable, then reachable: nothing is said about a restore until its node can be
// asked, and then it is said once.
func TestAnInterruptedRestoreIsReportedOnceItsNodeAnswers(t *testing.T) {
	e, fake, alerts := holdEngine(t, map[string]map[string]any{"app": {"Running": false, "StartedAt": priorStart}})
	if _, err := e.journalRestore(&store.Backup{ID: "b1", TargetName: "app"}, "n1", "app"); err != nil {
		t.Fatal(err)
	}
	e = afterRestart(e)
	fake.unreachable = true

	e.ReconcileWorkloadHolds(context.Background(), time.Now())

	silent := onlyHold(t, e)
	if len(*alerts) != 0 || silent.NeedsOperator || silent.Attempts != 1 || silent.NextAttemptAt == 0 {
		t.Fatalf("a silent node is waited for: alerts %v, row %+v", *alerts, silent)
	}

	fake.unreachable = false
	e.ReconcileWorkloadHolds(context.Background(), muchLater())

	if len(*alerts) != 1 || !strings.Contains((*alerts)[0], "Restore interrupted: app") {
		t.Errorf("alerts = %v", *alerts)
	}
	if answered := onlyHold(t, e); !answered.NeedsOperator || answered.Attempts != 2 {
		t.Errorf("row = %+v", answered)
	}
	if len(fake.calls) != 0 {
		t.Errorf("an interrupted restore changes no container's state: %v", fake.calls)
	}
}

func TestARestoreIsNotJournaledOnACatalogThatCannotTakeIt(t *testing.T) {
	e, _, _ := holdEngine(t, nil)
	if err := e.Store.Close(); err != nil {
		t.Fatal(err)
	}

	_, err := e.journalRestore(&store.Backup{ID: "b1", TargetName: "app"}, "n1", "app")

	if !errors.Is(err, ErrHoldNotJournaled) {
		t.Errorf("err = %v", err)
	}
	// That a restore does not start without its record is checked through Restore
	// itself in restorejournalrefused_test.go.
}

// Unreachable, then reachable, for a hold: the row waits with what was found, and
// the container is released when the node answers again.
func TestAHoldOnASilentNodeIsReleasedOnceItAnswers(t *testing.T) {
	e, fake, _ := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": true, "StartedAt": priorStart}})
	addHolds(t, e, store.WorkloadHold{ID: "op:app", NodeID: "n1", ContainerID: "app", OpID: "op", Name: "app", Kind: holdKindPause, State: holdStateAcquired, PriorStartedAt: priorStart})
	fake.unreachable = true

	e.ReconcileWorkloadHolds(context.Background(), time.Now())

	if waiting := onlyHold(t, e); waiting.Attempts != 1 || !strings.Contains(waiting.Outcome, "did not answer") {
		t.Fatalf("row = %+v", waiting)
	}

	fake.unreachable = false
	e.ReconcileWorkloadHolds(context.Background(), muchLater())

	if rows := listHolds(t, e); len(rows) != 0 || !slices.Equal(fake.calls, []string{"unpause app"}) {
		t.Errorf("rows = %+v, calls = %v", rows, fake.calls)
	}
}

// A restart is often what brought the node back, so the first pass after one does
// not wait out a schedule the previous process set. What waits for somebody still does.
func TestAStartTriesEveryRowWhateverItsSchedule(t *testing.T) {
	e, fake, _ := holdEngine(t, map[string]map[string]any{
		"app":   {"Running": true, "Paused": true, "StartedAt": priorStart},
		"given": {"Running": true, "Paused": true, "StartedAt": priorStart},
	})
	pausedRow := func(id string) store.WorkloadHold {
		return store.WorkloadHold{ID: "op:" + id, NodeID: "n1", ContainerID: id, OpID: "op", Name: id, Kind: holdKindPause, State: holdStateAcquired, PriorStartedAt: priorStart}
	}
	addHolds(t, e, pausedRow("app"), pausedRow("given"))
	notYet := time.Now().Add(holdRetryMaxDelay).Unix()
	if err := e.Store.RecordWorkloadHoldAttempt("op:app", "its node did not answer", notYet, false); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.RecordWorkloadHoldAttempt("op:given", "it could not be released", 0, true); err != nil {
		t.Fatal(err)
	}

	e.ReconcileWorkloadHolds(context.Background(), time.Now())
	if len(fake.calls) != 0 {
		t.Fatalf("the loop tried a row that was not due: %v", fake.calls)
	}

	afterRestart(e).ReconcileWorkloadHoldsAtStart(context.Background())

	if !slices.Equal(fake.calls, []string{"unpause app"}) {
		t.Errorf("calls = %v", fake.calls)
	}
	if left := onlyHold(t, e); left.ContainerID != "given" {
		t.Errorf("row = %+v", left)
	}
}

// DockBack shutting down is not something the node did, so it does not use up an attempt.
func TestAShutdownIsNotRecordedAsAnAttempt(t *testing.T) {
	e, _, _ := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": true, "StartedAt": priorStart}})
	addHolds(t, e, store.WorkloadHold{ID: "op:app", NodeID: "n1", ContainerID: "app", OpID: "op", Name: "app", Kind: holdKindPause, State: holdStateAcquired, PriorStartedAt: priorStart})
	stopping, stop := context.WithCancel(context.Background())
	stop()

	e.ReconcileWorkloadHoldsAtStart(stopping)
	if err := e.RetryCleanup(stopping, "op:app"); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}

	if left := onlyHold(t, e); left.Attempts != 0 || left.Outcome != "" {
		t.Errorf("row = %+v", left)
	}
}

func TestHoldRetryDelayGrowsToItsCeiling(t *testing.T) {
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour}
	for index, delay := range want {
		if got := holdRetryDelay(index + 1); got != delay {
			t.Errorf("after %d attempts: %s, want %s", index+1, got, delay)
		}
	}
	if got := holdRetryDelay(holdRetryMaxAttempts * 4); got != holdRetryMaxDelay {
		t.Errorf("the wait must never pass its ceiling: %s", got)
	}
}

// Bounded retry: a release that never works is tried a fixed number of times, then
// handed to somebody, once, with the row still there.
func TestARowThatNeverSettlesStopsBeingRetried(t *testing.T) {
	e, fake, alerts := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": true, "StartedAt": priorStart}})
	addHolds(t, e, store.WorkloadHold{ID: "op:app", NodeID: "n1", ContainerID: "app", OpID: "op", Name: "app", Kind: holdKindPause, State: holdStateAcquired, PriorStartedAt: priorStart})
	fake.refuse = map[string]bool{"unpause": true}

	now := time.Now()
	for range 2 * holdRetryMaxAttempts {
		now = now.Add(2 * holdRetryMaxDelay)
		e.ReconcileWorkloadHolds(context.Background(), now)
	}

	if len(fake.calls) != holdRetryMaxAttempts {
		t.Errorf("%d attempts were made, want %d", len(fake.calls), holdRetryMaxAttempts)
	}
	given := onlyHold(t, e)
	if given.Attempts != holdRetryMaxAttempts || !given.NeedsOperator || given.NextAttemptAt != 0 {
		t.Errorf("row = %+v", given)
	}
	if !strings.Contains(given.Outcome, "could not be released") {
		t.Errorf("the last result must stay readable: %q", given.Outcome)
	}
	if len(*alerts) != 1 || !strings.Contains((*alerts)[0], "Cleanup needs you: app") {
		t.Errorf("alerts = %v, want giving up said once", *alerts)
	}
}

// The loop runs for as long as the process does, so it must keep its hands off a
// hold that the backup which took it is still using.
func TestTheRetryLoopLeavesAHoldInUseAlone(t *testing.T) {
	e, fake, _ := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": false, "StartedAt": priorStart}})
	cli, err := e.Reg.Get("n1")
	if err != nil {
		t.Fatal(err)
	}
	result, err := e.hold(context.Background(), cli, "n1", "app", "op", PausePause, false)
	if err != nil {
		t.Fatal(err)
	}
	fake.states["app"]["Paused"] = true

	e.ReconcileWorkloadHolds(context.Background(), muchLater())

	if !slices.Equal(fake.calls, []string{"pause app"}) {
		t.Fatalf("the container was released under its backup: %v", fake.calls)
	}
	if _, err := e.DismissCleanup(holdRowID("op", "app")); !errors.Is(err, ErrHoldBusy) {
		t.Errorf("a hold in use is not anybody's to dismiss: %v", err)
	}
	result.resume()
	if rows := listHolds(t, e); len(rows) != 0 {
		t.Errorf("rows = %+v", rows)
	}
}

// A backup that found its container already paused is copying it on the strength of
// that. An older row for the same container waits until the backup is done.
func TestAnOlderRowWaitsWhileItsContainerIsBeingBackedUp(t *testing.T) {
	e, fake, _ := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": true, "StartedAt": priorStart}})
	addHolds(t, e, store.WorkloadHold{ID: "earlier:app", NodeID: "n1", ContainerID: "app", OpID: "earlier", Name: "app", Kind: holdKindPause, State: holdStateAcquired, PriorStartedAt: priorStart})
	leave := e.useContainer("n1", "app")

	e.ReconcileWorkloadHolds(context.Background(), time.Now())
	if err := e.RetryCleanup(context.Background(), "earlier:app"); !errors.Is(err, ErrHoldBusy) {
		t.Errorf("err = %v", err)
	}

	if waiting := onlyHold(t, e); len(fake.calls) != 0 || waiting.Attempts != 0 {
		t.Fatalf("the container was touched under a backup: calls %v, row %+v", fake.calls, waiting)
	}
	leave()
	e.ReconcileWorkloadHolds(context.Background(), time.Now())
	if rows := listHolds(t, e); len(rows) != 0 || !slices.Equal(fake.calls, []string{"unpause app"}) {
		t.Errorf("rows = %+v, calls = %v", rows, fake.calls)
	}
}

// A stop that cannot be proved DockBack's is left stopped, as before, and now stays
// on record until somebody has seen it.
func TestAStopThatCannotBeProvedWaitsForSomebody(t *testing.T) {
	longAgo := time.Now().Add(-24 * time.Hour)
	e, fake, alerts := holdEngine(t, map[string]map[string]any{"app": {"Running": false, "StartedAt": priorStart, "FinishedAt": time.Now().Format(time.RFC3339Nano)}})
	addHolds(t, e, store.WorkloadHold{ID: "op:app", NodeID: "n1", ContainerID: "app", OpID: "op", Name: "app", Kind: holdKindStop, State: holdStateIntent, PriorStartedAt: priorStart, CreatedAt: longAgo.Unix()})

	e.ReconcileWorkloadHolds(context.Background(), time.Now())
	e.ReconcileWorkloadHolds(context.Background(), muchLater())

	if len(fake.calls) != 0 {
		t.Errorf("calls = %v", fake.calls)
	}
	if left := onlyHold(t, e); !left.NeedsOperator || left.Attempts != 1 {
		t.Errorf("row = %+v", left)
	}
	if len(*alerts) != 1 || !strings.Contains((*alerts)[0], "Container left stopped: app") {
		t.Errorf("alerts = %v", *alerts)
	}

	// The operator starts it and asks again: nothing is left to settle.
	fake.states["app"]["Running"] = true
	if err := e.RetryCleanup(context.Background(), "op:app"); err != nil {
		t.Fatal(err)
	}
	if rows := listHolds(t, e); len(rows) != 0 {
		t.Errorf("rows = %+v", rows)
	}
}

func TestDismissingCleanupRemovesItAndSaysWhatItWas(t *testing.T) {
	e, _, _ := holdEngine(t, nil)
	addHolds(t, e, store.WorkloadHold{ID: "op:app", NodeID: "n1", ContainerID: "app", OpID: "op", Name: "app", Kind: holdKindStop, State: holdStateAcquired})

	dismissed, err := e.DismissCleanup("op:app")

	if err != nil || dismissed.Name != "app" || dismissed.Kind != holdKindStop {
		t.Errorf("dismissed = %+v, %v", dismissed, err)
	}
	if rows := listHolds(t, e); len(rows) != 0 {
		t.Errorf("rows = %+v", rows)
	}
	if _, err := e.DismissCleanup("op:app"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a second dismissal: %v", err)
	}
}

func TestUnfinishedCleanupLeavesOutHoldsInUse(t *testing.T) {
	e, _, _ := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": false, "StartedAt": priorStart}})
	cli, err := e.Reg.Get("n1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.hold(context.Background(), cli, "n1", "app", "op", PausePause, false); err != nil {
		t.Fatal(err)
	}
	addHolds(t, e, store.WorkloadHold{ID: "earlier:other", NodeID: "n1", ContainerID: "other", OpID: "earlier", Name: "other", Kind: holdKindPause, State: holdStateAcquired})

	unfinished, err := e.UnfinishedCleanup()

	if err != nil || len(unfinished) != 1 || unfinished[0].Name != "other" {
		t.Errorf("unfinished = %+v, %v", unfinished, err)
	}
}

const (
	nextcloudImage  = "nextcloud:29"
	maintenanceOff  = "exec app"
	customHooksJSON = `{"pre":["touch /tmp/frozen"],"post":["rm /tmp/frozen"]}`
)

func hookWindow(state, image string) store.WorkloadHold {
	return store.WorkloadHold{ID: "op:hooks:app", NodeID: "n1", ContainerID: "app", OpID: "op", Name: "app", Kind: holdKindHooks, State: state, Detail: image}
}

// A window a dead process left open has its post-hooks run, as before. If they fail
// and are DockBack's own, which are safe to repeat, they are run again until they work.
func TestAWindowWithOnlyBuiltInHooksIsRetriedUntilItCloses(t *testing.T) {
	e, fake, alerts := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": false}})
	addHolds(t, e, hookWindow(holdStateAcquired, nextcloudImage))
	fake.runsHooks, fake.hookExit = true, 1

	e.ReconcileWorkloadHolds(context.Background(), time.Now())

	failed := onlyHold(t, e)
	if failed.State != holdStateReleasing || failed.NeedsOperator || failed.Attempts != 1 || !strings.Contains(failed.Outcome, "maintenance:mode --off") {
		t.Fatalf("row = %+v", failed)
	}
	if len(*alerts) != 1 || !strings.Contains((*alerts)[0], "Post-backup hook failed: app") {
		t.Errorf("alerts = %v", *alerts)
	}

	fake.hookExit = 0
	e.ReconcileWorkloadHolds(context.Background(), muchLater())

	if rows := listHolds(t, e); len(rows) != 0 {
		t.Errorf("rows = %+v", rows)
	}
	if !slices.Equal(fake.calls, []string{maintenanceOff, maintenanceOff}) {
		t.Errorf("calls = %v", fake.calls)
	}
	if len(*alerts) != 1 {
		t.Errorf("a retry is not news: %v", *alerts)
	}
}

// An operator's own post-hook that was started once is not run a second time unless
// they ask: nothing here knows what running it twice does.
func TestAWindowWithCustomHooksIsRunAgainOnlyWhenAsked(t *testing.T) {
	e, fake, alerts := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": false}})
	if err := e.Store.SetSetting(HooksSettingKey("n1", "app"), customHooksJSON); err != nil {
		t.Fatal(err)
	}
	addHolds(t, e, hookWindow(holdStateReleasing, "image:1"))
	fake.runsHooks = true

	e.ReconcileWorkloadHolds(context.Background(), time.Now())
	e.ReconcileWorkloadHolds(context.Background(), muchLater())

	if len(fake.calls) != 0 {
		t.Fatalf("a custom post-hook was run a second time unasked: %v", fake.calls)
	}
	if waiting := onlyHold(t, e); !waiting.NeedsOperator || waiting.Attempts != 1 {
		t.Errorf("row = %+v", waiting)
	}
	if len(*alerts) != 1 || !strings.Contains((*alerts)[0], "may not have finished: app") {
		t.Errorf("alerts = %v", *alerts)
	}

	if err := e.RetryCleanup(context.Background(), "op:hooks:app"); err != nil {
		t.Fatal(err)
	}

	if rows := listHolds(t, e); len(rows) != 0 || !slices.Equal(fake.calls, []string{"exec app"}) {
		t.Errorf("rows = %+v, calls = %v", rows, fake.calls)
	}
}

// A window that never got as far as its post-hooks has them run once, whoever wrote
// them: that is the run the operator configured.
func TestAWindowLeftOpenHasItsCustomHooksRunOnce(t *testing.T) {
	e, fake, _ := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": false}})
	if err := e.Store.SetSetting(HooksSettingKey("n1", "app"), customHooksJSON); err != nil {
		t.Fatal(err)
	}
	addHolds(t, e, hookWindow(holdStateAcquired, "image:1"))
	fake.runsHooks, fake.hookExit = true, 1

	e.ReconcileWorkloadHolds(context.Background(), time.Now())
	e.ReconcileWorkloadHolds(context.Background(), muchLater())

	if !slices.Equal(fake.calls, []string{"exec app"}) {
		t.Errorf("calls = %v, want the post-hook run once", fake.calls)
	}
	if failed := onlyHold(t, e); !failed.NeedsOperator || failed.State != holdStateReleasing || !strings.Contains(failed.Outcome, "rm /tmp/frozen") {
		t.Errorf("row = %+v", failed)
	}
}
