package backup

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"

	"dockback/internal/dockercli"
	"dockback/internal/notify"
	"dockback/internal/store"
)

// The hold journal. Letting go of a paused or stopped container is a goroutine
// defer, which does not run when the process dies, and an upgrade during a hold is
// enough for that. So the intent is written before the Docker call, marked acquired
// after it, and cleared only once the container is confirmed released. Whatever is
// left is reconciled against a fresh inspect: at the next start, and for as long as
// this process runs.
//
// Nothing is held that is not on record first (DBC-003), and a row that could not
// be settled stays, with what was found and how often it was tried, until it is
// settled or somebody dismisses it. An alert tells whoever is there. The row is
// what remembers.

const (
	holdKindPause   = "pause"
	holdKindStop    = "stop"
	holdKindRestore = "restore"
	holdKindHooks   = "hooks"

	holdStateIntent   = "intent"
	holdStateAcquired = "acquired"
	// holdStateReleasing is a hook window whose post-hooks have been started at
	// least once, so running them now would be running them again.
	holdStateReleasing = "releasing"

	// holdStopWindow is how long after an intent a stop can still be the one that
	// intent describes. ContainerStop waits for a container's grace period at most.
	holdStopWindow = 2 * time.Minute
	// holdClockTolerance allows for the node's clock differing from this one's.
	holdClockTolerance = time.Minute
	// holdInspectTimeout bounds one row, so an unreachable node cannot hold up start.
	holdInspectTimeout = 15 * time.Second
	// holdSettleTimeout bounds settling a hold whose own context was canceled.
	holdSettleTimeout = 30 * time.Second

	// A row that could not be settled is tried again after holdRetryFirstDelay, then
	// after twice as long each time up to holdRetryMaxDelay, holdRetryMaxAttempts
	// times in all: about a day, which outlasts a node that is being rebooted or
	// repaired. After that it waits for somebody to ask.
	holdRetryFirstDelay  = time.Minute
	holdRetryMaxDelay    = time.Hour
	holdRetryMaxAttempts = 30
)

// ErrHoldNotJournaled says the journal could not take a row, so whatever the row
// was to announce has not been done: a hold that is not on record could not be
// released after a restart.
var ErrHoldNotJournaled = errors.New("the hold journal could not be written")

// ErrHoldBusy says the row, or the container it is about, is being worked on right
// now: by the operation that took the hold, a backup or restore of the same
// container, or another attempt at settling it.
var ErrHoldBusy = errors.New("this is being worked on right now — try again in a moment")

func holdRowID(opID, containerID string) string { return opID + ":" + containerID }

// journalHold writes a row and claims it for the operation that is about to act on
// it. The claim is what keeps the retry loop off a hold that is still in use.
func (e *Engine) journalHold(row store.WorkloadHold) error {
	if err := e.Store.AddWorkloadHold(row); err != nil {
		return fmt.Errorf("%w: %v", ErrHoldNotJournaled, err)
	}
	e.holdClaims.Store(row.ID, struct{}{})
	return nil
}

// disownHold ends a claim. The row, if it is still there, is then the retry loop's.
func (e *Engine) disownHold(rowID string) { e.holdClaims.Delete(rowID) }

// journalHoldIntent records that this operation is about to pause or stop a running
// container. A container that is already paused or stopped is somebody else's: it
// gets no row, so it can never be mistaken for one this operation took down, and
// alreadyHeld says which of the two it is. An error means there is no row and the
// container must not be touched.
func (e *Engine) journalHoldIntent(ctx context.Context, cli *client.Client, nodeID, opID, containerID, kind string) (alreadyHeld string, err error) {
	insp, err := cli.ContainerInspect(ctx, containerID)
	if err != nil {
		return "", fmt.Errorf("its state could not be read first: %w", err)
	}
	if insp.ContainerJSONBase == nil || insp.State == nil {
		return "", errors.New("its node did not report its state")
	}
	if insp.State.Paused {
		return QuiesceAlreadyPaused, nil
	}
	if !insp.State.Running {
		return QuiesceAlreadyStopped, nil
	}
	return "", e.journalHold(store.WorkloadHold{
		ID: holdRowID(opID, containerID), NodeID: nodeID, ContainerID: containerID, OpID: opID,
		Name: strings.TrimPrefix(insp.Name, "/"), Kind: kind, State: holdStateIntent,
		PriorStartedAt: insp.State.StartedAt, CreatedAt: time.Now().Unix(),
	})
}

// journalHoldAcquired records that the pause or stop happened. A row left saying
// "intent" is still settled, by the weaker proof an intent allows.
func (e *Engine) journalHoldAcquired(opID, containerID string) {
	if err := e.Store.SetWorkloadHoldState(holdRowID(opID, containerID), holdStateAcquired); err != nil {
		e.logf(opID, "WARN", "Could not record that the container is now held (%v) — the journal still says it was about to be", err)
	}
}

// withdrawHoldIntent takes back the intent of a stop that turned out to be somebody
// else's: the container was running when the journal looked and stopped by the time
// the daemon was asked. Left on record, the intent would be settled as this
// operation's stop, and the container started.
func (e *Engine) withdrawHoldIntent(opID, containerID string) {
	rowID := holdRowID(opID, containerID)
	defer e.disownHold(rowID)
	e.logf(opID, "INFO", "The container was stopped by somebody else just before this stop reached it — it is left stopped, and is not started after the copy")
	if err := e.Store.DeleteWorkloadHold(rowID); err != nil {
		e.logf(opID, "WARN", "Its journal entry could not be cleared (%v) — DockBack may start the container when it next settles its journal. Stop it again if it does", err)
	}
}

// clearHold ends a hold that was released. A row that cannot be deleted is found
// again by the retry loop, which sees a running container and clears it.
func (e *Engine) clearHold(opID, containerID string) {
	rowID := holdRowID(opID, containerID)
	defer e.disownHold(rowID)
	if err := e.Store.DeleteWorkloadHold(rowID); err != nil {
		e.logf(opID, "WARN", "The container was released, but its journal entry could not be cleared yet: %v", err)
	}
}

// holdNotReleased keeps a hold on record when the run that took it could not let it
// go, and raises the failure that matters most in a backup that has otherwise
// worked: an application still down because of it. The retry loop takes it from here.
func (e *Engine) holdNotReleased(opID, containerID, state string, cause error) {
	rowID := holdRowID(opID, containerID)
	defer e.disownHold(rowID)
	name := short(containerID)
	row, err := e.Store.GetWorkloadHold(rowID)
	if err == nil {
		name = row.Name
		e.recordSettlement(row, tryAgain(fmt.Sprintf("it could not be brought back and is still %s: %v", state, cause)), time.Now())
	}
	e.notify(notify.KindBackupFailed, "Container left "+state+" after a backup: "+name,
		fmt.Sprintf("DockBack could not bring %s back after holding it for a backup, so it is still %s. DockBack keeps trying. Start it by hand if it is needed now. %v", name, state, cause))
}

// settleUnconfirmedHold deals with a pause or stop that returned an error. Its fate
// is unknown when that error is a canceled context, so ask rather than assume: the
// run carries on without a hold, and must not leave one behind.
func (e *Engine) settleUnconfirmedHold(cli *client.Client, opID, containerID string) {
	rowID := holdRowID(opID, containerID)
	defer e.disownHold(rowID)
	row, err := e.Store.GetWorkloadHold(rowID)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), holdSettleTimeout)
	defer cancel()
	e.recordSettlement(row, e.reconcileHold(ctx, cli, row), time.Now())
}

// holdAction is what reconciliation does about one journal row.
type holdAction int

const (
	holdClear   holdAction = iota // nothing of ours is left to undo
	holdRelease                   // provably ours: let it go
	holdReport                    // cannot be proved ours: say so and leave it alone
)

// holdObservation is the container as a fresh inspect found it.
type holdObservation struct {
	exists, running, paused bool
	startedAt               string
	finishedAt              time.Time
}

// decideHoldRecovery is the decision that starts or unpauses somebody's container,
// so it is pure. It releases only what the row proves: an operator's stopped
// container stays stopped.
//
//   - A pause is this operation's only in the run of the container it was made in.
//     A pause does not survive a restart, so a container that has started again
//     since and is paused now was paused by somebody else, for a reason of their
//     own: it stays paused and the row has nothing left to undo. When either
//     start time is missing the run cannot be told apart, and the pause is
//     reported and left alone. What remains undecidable is a second pause in the
//     same run: ours was released by other means and somebody paused it again
//     before this row was settled. Nothing the daemon reports distinguishes the
//     two, so that one is still released.
//   - A stop is this operation's if the container has not run since. An acquired
//     stop proves it by the start time alone. An intent does not prove the stop
//     happened, so the exit must also fall where this stop would have.
//   - An interrupted restore is never started: its data may be half written.
func decideHoldRecovery(row store.WorkloadHold, seen holdObservation) holdAction {
	if row.Kind == holdKindRestore {
		return holdReport
	}
	if !seen.exists {
		return holdClear
	}
	if row.Kind == holdKindPause {
		return decidePauseRecovery(row, seen)
	}
	if seen.running || seen.startedAt != row.PriorStartedAt {
		return holdClear
	}
	if row.State == holdStateAcquired {
		return holdRelease
	}
	intentAt := time.Unix(row.CreatedAt, 0)
	if seen.finishedAt.After(intentAt.Add(-holdClockTolerance)) && seen.finishedAt.Before(intentAt.Add(holdStopWindow+holdClockTolerance)) {
		return holdRelease
	}
	return holdReport
}

// decidePauseRecovery is decideHoldRecovery for a pause.
func decidePauseRecovery(row store.WorkloadHold, seen holdObservation) holdAction {
	if !seen.paused {
		return holdClear
	}
	if row.PriorStartedAt == "" || seen.startedAt == "" {
		return holdReport
	}
	if seen.startedAt != row.PriorStartedAt {
		return holdClear
	}
	return holdRelease
}

// holdSettlement is what one attempt at settling a row came to.
type holdSettlement struct {
	// settled: nothing of this operation's is left to undo, so the row goes.
	settled bool
	// outcome says what was found instead, in words an operator can act on.
	outcome string
	// needsOperator: trying again without being asked could not finish it, or
	// would not be safe.
	needsOperator bool
}

func settledHold() holdSettlement            { return holdSettlement{settled: true} }
func tryAgain(outcome string) holdSettlement { return holdSettlement{outcome: outcome} }
func waitsForOperator(outcome string) holdSettlement {
	return holdSettlement{outcome: outcome, needsOperator: true}
}

// holdRetryDelay is the wait before the next automatic attempt, after this many
// that did not finish.
func holdRetryDelay(attempts int) time.Duration {
	delay := holdRetryFirstDelay
	for made := 1; made < attempts && delay < holdRetryMaxDelay; made++ {
		delay *= 2
	}
	return min(delay, holdRetryMaxDelay)
}

// recordSettlement writes down what an attempt came to: the row goes, or it stays
// with the outcome, the count and when the next attempt is due. Running out of
// attempts is said once, to whoever is there.
func (e *Engine) recordSettlement(row store.WorkloadHold, result holdSettlement, now time.Time) {
	if result.settled {
		if err := e.Store.DeleteWorkloadHold(row.ID); err != nil {
			e.logf("", "WARN", "%s is settled, but its journal entry could not be cleared yet: %v", row.Name, err)
		}
		return
	}
	attempts := row.Attempts + 1
	outOfAttempts := attempts >= holdRetryMaxAttempts
	needsOperator := result.needsOperator || outOfAttempts
	var nextAttemptAt int64
	if !needsOperator {
		nextAttemptAt = now.Add(holdRetryDelay(attempts)).Unix()
	}
	if err := e.Store.RecordWorkloadHoldAttempt(row.ID, result.outcome, nextAttemptAt, needsOperator); err != nil {
		e.logf("", "ERR", "Could not record what became of the cleanup for %s: %v", row.Name, err)
	}
	e.logf("", "WARN", "Cleanup for %s is not finished (attempt %d): %s", row.Name, attempts, result.outcome)
	gaveUpJustNow := outOfAttempts && !result.needsOperator && !row.NeedsOperator
	if !gaveUpJustNow {
		return
	}
	e.notify(notify.KindBackupFailed, "Cleanup needs you: "+row.Name,
		fmt.Sprintf("DockBack tried %d times to finish cleaning up after an operation on %s and has stopped trying. Last result: %s. Open Logs → Alerts to try again or dismiss it.", attempts, row.Name, result.outcome))
}

// ReconcileWorkloadHoldsAtStart settles what a previous process left, before
// anything else claims work. Every row that is not waiting for somebody is tried
// whatever its schedule says: a restart is often what brought the node back.
func (e *Engine) ReconcileWorkloadHoldsAtStart(ctx context.Context) {
	e.reconcileHolds(ctx, time.Now(), func(row store.WorkloadHold) bool { return !row.NeedsOperator })
}

// ReconcileWorkloadHolds is the retry loop's pass, for as long as the process
// runs: rows whose node could not answer, and cleanup this process could not
// finish at the time. It tries the rows whose next attempt is due.
func (e *Engine) ReconcileWorkloadHolds(ctx context.Context, now time.Time) {
	e.reconcileHolds(ctx, now, func(row store.WorkloadHold) bool {
		return !row.NeedsOperator && row.NextAttemptAt <= now.Unix()
	})
}

// reconcileHolds makes one attempt at each chosen row that no running operation
// owns. Repeating it is harmless: a settled row is gone, and an unpaused container
// has nothing to undo.
//
// Hook windows go last: a post-hook execs in the container, which cannot happen
// until a pause from the same run has been released.
func (e *Engine) reconcileHolds(ctx context.Context, now time.Time, chosen func(store.WorkloadHold) bool) {
	rows, err := e.Store.ListWorkloadHolds()
	if err != nil {
		e.logf("", "ERR", "Could not read the hold journal: %v", err)
		return
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Kind != holdKindHooks && rows[j].Kind == holdKindHooks })
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		if chosen(row) {
			_ = e.settleClaimed(ctx, row.ID, false, now)
		}
	}
}

// containerGate keeps a settlement and an operation off the same container at the
// same time. A backup that found its container already paused is copying it on the
// strength of that, and must not have it unpaused underneath by an older row.
func (e *Engine) containerGate(nodeID, containerID string) *sync.RWMutex {
	gate, _ := e.containerGates.LoadOrStore(nodeID+"/"+containerID, &sync.RWMutex{})
	return gate.(*sync.RWMutex)
}

// useContainer is an operation saying it is working on a container, until it calls
// what this returns. It waits out a settlement that is already under way.
func (e *Engine) useContainer(nodeID, containerID string) (leave func()) {
	gate := e.containerGate(nodeID, containerID)
	gate.RLock()
	return gate.RUnlock
}

// supersedeEarlierWindows drops older hook windows on a container once a newer one
// has run its post-hooks: the same hooks have now run after whatever those rows
// were waiting for, and the newer row says how that went.
func (e *Engine) supersedeEarlierWindows(nodeID, containerID, newestRowID string) {
	rows, err := e.Store.ListWorkloadHolds()
	if err != nil {
		return
	}
	for _, row := range rows {
		earlierWindow := row.Kind == holdKindHooks && row.NodeID == nodeID && row.ContainerID == containerID && row.ID != newestRowID
		_, inUse := e.holdClaims.Load(row.ID)
		if !earlierWindow || inUse {
			continue
		}
		if err := e.Store.DeleteWorkloadHold(row.ID); err != nil {
			e.logf("", "WARN", "An older unfinished cleanup for %s could not be cleared: %v", row.Name, err)
		}
	}
}

// UnfinishedCleanup lists the rows no running operation owns: what is waiting for
// another attempt, or for somebody to act.
func (e *Engine) UnfinishedCleanup() ([]store.WorkloadHold, error) {
	rows, err := e.Store.ListWorkloadHolds()
	if err != nil {
		return nil, err
	}
	unfinished := make([]store.WorkloadHold, 0, len(rows))
	for _, row := range rows {
		if _, claimed := e.holdClaims.Load(row.ID); !claimed {
			unfinished = append(unfinished, row)
		}
	}
	return unfinished, nil
}

// RetryCleanup is an operator asking for one more attempt at a row, now. Asking is
// what allows a hook window's own commands to be run a second time.
func (e *Engine) RetryCleanup(ctx context.Context, rowID string) error {
	return e.settleClaimed(ctx, rowID, true, time.Now())
}

// DismissCleanup is an operator saying a row needs nothing more: they have dealt
// with it, or it is not worth dealing with. It returns the row as it was, for the
// audit trail.
func (e *Engine) DismissCleanup(rowID string) (store.WorkloadHold, error) {
	if _, busy := e.holdClaims.LoadOrStore(rowID, struct{}{}); busy {
		return store.WorkloadHold{}, ErrHoldBusy
	}
	defer e.disownHold(rowID)
	row, err := e.Store.GetWorkloadHold(rowID)
	if err != nil {
		return store.WorkloadHold{}, err
	}
	return row, e.Store.DeleteWorkloadHold(rowID)
}

// settleClaimed makes one attempt at a row nobody else is working on, on a container
// nothing else is using. The row is read again once claimed: its owner may have
// cleared it a moment ago.
func (e *Engine) settleClaimed(ctx context.Context, rowID string, askedByOperator bool, now time.Time) error {
	if _, busy := e.holdClaims.LoadOrStore(rowID, struct{}{}); busy {
		return ErrHoldBusy
	}
	defer e.disownHold(rowID)
	row, err := e.Store.GetWorkloadHold(rowID)
	if err != nil {
		return err
	}
	gate := e.containerGate(row.NodeID, row.ContainerID)
	if !gate.TryLock() {
		return ErrHoldBusy
	}
	defer gate.Unlock()
	result := e.settle(ctx, row, askedByOperator)
	if !result.settled && ctx.Err() != nil {
		// DockBack shutting down is not something the node did.
		return ctx.Err()
	}
	e.recordSettlement(row, result, now)
	return nil
}

// settle works out what one row needs and does it, if it is safe to.
func (e *Engine) settle(ctx context.Context, row store.WorkloadHold, askedByOperator bool) holdSettlement {
	if row.Kind == holdKindRestore {
		return e.settleInterruptedRestore(ctx, row)
	}
	cli, err := e.Reg.Get(row.NodeID)
	if err != nil {
		return tryAgain(fmt.Sprintf("its node is not connected: %v", err))
	}
	rowCtx, cancel := context.WithTimeout(ctx, holdInspectTimeout)
	defer cancel()
	if row.Kind == holdKindHooks {
		return e.settleHookWindow(rowCtx, cli, row, askedByOperator)
	}
	return e.reconcileHold(rowCtx, cli, row)
}

// settleHookWindow finishes a hook window that is still open. Post-hooks that never
// started are the same lines the operator chose to run after every backup, so they
// are run. Post-hooks that were started once are another matter: the built-in ones
// are safe to repeat, and an operator's own commands are repeated only when the
// operator asks, because nothing here knows what running them twice does.
func (e *Engine) settleHookWindow(ctx context.Context, cli *client.Client, row store.WorkloadHold, askedByOperator bool) holdSettlement {
	insp, err := cli.ContainerInspect(ctx, row.ContainerID)
	if client.IsErrNotFound(err) {
		return settledHold()
	}
	if err != nil || insp.ContainerJSONBase == nil || insp.State == nil {
		return tryAgain(fmt.Sprintf("its node did not answer: %v", err))
	}
	if insp.State.Paused {
		return tryAgain("it is paused, and a hook cannot run in a paused container")
	}
	if !insp.State.Running {
		return e.windowLeftOnAStoppedContainer(row)
	}
	_, post := e.gatherHooks(row.Detail, row.NodeID, row.Name)
	startedBefore := row.State == holdStateReleasing
	if startedBefore && !askedByOperator && !onlyPresets(post) {
		return e.windowNeedsItsOperator(row)
	}
	bracket := e.newHookBracket(cli, row.NodeID, row.ContainerID, row.Name, row.Detail, row.OpID, nil, post)
	if !startedBefore {
		e.logf("", "WARN", "%s's backup window was left open when DockBack stopped — running its post-hooks now", row.Name)
	}
	return bracket.closeWindow(row.ID, !startedBefore)
}

func (e *Engine) windowLeftOnAStoppedContainer(row store.WorkloadHold) holdSettlement {
	if !row.NeedsOperator {
		e.logf("", "WARN", "%s has a backup window DockBack could not close: it is stopped, so its post-hooks did not run", row.Name)
		e.notify(notify.KindBackupFailed, "Post-backup hooks not run: "+row.Name,
			fmt.Sprintf("DockBack could not close %s's backup window, and the container is stopped now, so its post-hooks could not run. It may start up in the state its pre-hooks left it in, such as maintenance mode.", row.Name))
	}
	return waitsForOperator("it is stopped, so its post-hooks could not run. It may start up in the state its pre-hooks left it in, such as maintenance mode. Start it and try again, or dismiss this once you have checked it.")
}

func (e *Engine) windowNeedsItsOperator(row store.WorkloadHold) holdSettlement {
	if !row.NeedsOperator {
		e.notify(notify.KindBackupFailed, "Post-backup hooks may not have finished: "+row.Name,
			fmt.Sprintf("The post-hooks that end %s's backup window were started and did not finish cleanly. They include your own commands, which DockBack does not run a second time by itself. Check the application, then try again or dismiss it in Logs → Alerts.", row.Name))
	}
	return waitsForOperator(withLastOutcome(row, "its post-hooks were started and did not finish cleanly. They include your own commands, which DockBack does not run a second time by itself. Check the application, then try again or dismiss this."))
}

// withLastOutcome keeps what an earlier attempt found in front of a newer, more
// general explanation, so the reason is not lost by explaining the wait.
func withLastOutcome(row store.WorkloadHold, explanation string) string {
	if row.Outcome == "" || strings.Contains(row.Outcome, explanation) {
		return explanation
	}
	return row.Outcome + " — " + explanation
}

// reconcileHold settles a pause or a stop against a fresh inspect.
func (e *Engine) reconcileHold(ctx context.Context, cli *client.Client, row store.WorkloadHold) holdSettlement {
	var seen holdObservation
	insp, err := cli.ContainerInspect(ctx, row.ContainerID)
	switch {
	case client.IsErrNotFound(err):
	case err != nil || insp.ContainerJSONBase == nil || insp.State == nil:
		return tryAgain(fmt.Sprintf("its node did not answer: %v", err))
	default:
		seen = holdObservation{exists: true, running: insp.State.Running && !insp.State.Paused, paused: insp.State.Paused, startedAt: insp.State.StartedAt}
		seen.finishedAt, _ = time.Parse(time.RFC3339Nano, insp.State.FinishedAt)
	}
	switch decideHoldRecovery(row, seen) {
	case holdRelease:
		return e.releaseOrphanedHold(ctx, cli, row)
	case holdReport:
		return e.holdThatCannotBeProved(row)
	}
	return settledHold()
}

// heldAs is how a held container is described to the operator, and what they do
// to let it go, by the kind of hold.
func heldAs(kind string) (state, verb, undo string) {
	if kind == holdKindPause {
		return "paused", "pause", "Unpause"
	}
	return "stopped", "stop", "Start"
}

func (e *Engine) holdThatCannotBeProved(row store.WorkloadHold) holdSettlement {
	state, verb, undo := heldAs(row.Kind)
	if !row.NeedsOperator {
		e.logf("", "WARN", "%s is %s and DockBack cannot prove that it did this, so it has been left %s — %s it if it should be running", row.Name, state, state, strings.ToLower(undo))
		e.notify(notify.KindRestoreFailed, "Container left "+state+": "+row.Name,
			fmt.Sprintf("DockBack stopped unexpectedly while about to %s %s for a backup. It is %s now, but that may not have been DockBack, so it was left alone. %s it if it should be running.", verb, row.Name, state, undo))
	}
	return waitsForOperator(fmt.Sprintf("it is %s, and DockBack cannot prove that it did this, so it was left %s. %s it if it should be running, then dismiss this.", state, state, undo))
}

func (e *Engine) releaseOrphanedHold(ctx context.Context, cli *client.Client, row store.WorkloadHold) holdSettlement {
	var err error
	if row.Kind == holdKindPause {
		err = cli.ContainerUnpause(ctx, row.ContainerID)
	} else {
		err = cli.ContainerStart(ctx, row.ContainerID, container.StartOptions{})
	}
	if err != nil {
		e.logf("", "ERR", "Could not release %s after its %s for a backup: %v", row.Name, row.Kind, err)
		return tryAgain(fmt.Sprintf("it is still held (%s) and could not be released: %v", row.Kind, err))
	}
	e.logf("", "WARN", "%s was left %sd by a backup, and has been released", row.Name, row.Kind)
	e.notify(notify.KindBackupFailed, "Container released after an interrupted backup: "+row.Name,
		fmt.Sprintf("A backup left %s held (%s) without letting it go, and DockBack has now released it. The container was down or frozen for that whole time.", row.Name, row.Kind))
	return settledHold()
}

// journalRestore records a restore for as long as it runs, and returns the row's id.
// Its data may be half written if it never finishes, so nothing starts the
// container afterwards: the row exists to keep the explanation, which a restart
// used to erase. One backup can be restored onto several nodes, so the node and the
// container are part of which restore this is.
func (e *Engine) journalRestore(b *store.Backup, nodeID, containerID string) (rowID string, err error) {
	rowID = holdRowID(b.ID, holdKindRestore+":"+nodeID+":"+containerID)
	return rowID, e.journalHold(store.WorkloadHold{
		ID: rowID, NodeID: nodeID, ContainerID: containerID, OpID: b.ID, Name: b.TargetName,
		Kind: holdKindRestore, State: holdStateIntent, CreatedAt: time.Now().Unix(),
	})
}

// clearRestore ends the record of a restore that returned, whichever way it went:
// the restore itself has said how, and rolled back what it could. A row that cannot
// be deleted stays claimed, so this process does not report its own finished
// restore as an interrupted one.
func (e *Engine) clearRestore(rowID string) {
	if err := e.Store.DeleteWorkloadHold(rowID); err != nil {
		e.logf("", "WARN", "The restore finished, but its journal entry could not be cleared: %v — the next start will report it as interrupted", err)
		return
	}
	e.disownHold(rowID)
}

// noteRestoreSnapshot adds the rollback point to a journaled restore.
func (e *Engine) noteRestoreSnapshot(rowID, snapID string) {
	if err := e.Store.SetWorkloadHoldDetail(rowID, snapID); err != nil {
		e.logf("", "WARN", "Could not record the safety snapshot %s against this restore: %v", short(snapID), err)
	}
}

// settleInterruptedRestore explains a restore that a dead process left unfinished.
// The one thing done for it is giving a set-aside original its name back, which
// takes a node that answers, so a silent node is waited for. The container is never
// started: its data may be partly restored. The row then stays until somebody who
// has looked at the application dismisses it.
func (e *Engine) settleInterruptedRestore(ctx context.Context, row store.WorkloadHold) holdSettlement {
	if row.NeedsOperator {
		return waitsForOperator(row.Outcome)
	}
	rowCtx, cancel := context.WithTimeout(ctx, holdInspectTimeout)
	defer cancel()
	if err := e.Reg.Ping(rowCtx, row.NodeID); err != nil {
		return tryAgain(fmt.Sprintf("a restore of it was interrupted, and its node cannot be reached to see what was left: %v", err))
	}
	undo := "No safety snapshot had been taken."
	if row.Detail != "" {
		undo = fmt.Sprintf("Restore the safety snapshot %s to undo it.", short(row.Detail))
	}
	if cli, err := e.Reg.Get(row.NodeID); err == nil && dockercli.RestorePriorName(rowCtx, cli, row.Name) {
		undo += fmt.Sprintf(" The original container had been set aside, and is back under the name %s.", row.Name)
	}
	e.logf("", "ERR", "A restore of %s was interrupted when DockBack stopped. It was not resumed, and %s was not started, because its data may be partly restored. %s", row.Name, row.Name, undo)
	e.notify(notify.KindRestoreFailed, "Restore interrupted: "+row.Name,
		fmt.Sprintf("DockBack stopped during a restore of %s, so it may be stopped with partly restored data. It was left as it is. %s", row.Name, undo))
	return waitsForOperator(fmt.Sprintf("a restore of it was interrupted when DockBack stopped. It was not resumed and not started, because its data may be partly restored. %s Dismiss this once you have dealt with it.", undo))
}
