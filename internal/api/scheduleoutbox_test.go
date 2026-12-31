package api

import (
	"strings"
	"testing"
	"time"

	"dockback/internal/store"
)

// DBC-011: what a fired window owes, as the catalog records it. These name what
// the fix added; the scheduler seen from outside is in schedule_test.go.

const (
	scheduleOpsLog       = "ops:schedule"
	finishingWindowLine  = "Finishing the"
	coveredByNewerLine   = "the newer run covers them"
	notInThePlanLine     = "not in the plan recorded for its window"
	snapshotSkippedLine  = "Skipping app-consistent snapshot"
	unreadablePlan       = "{}"
	targetsOfABrokenPlan = 2
	// Seeded windows fired this long ago: after the window that was due, so the
	// schedule is not due again, and before now, so they are an earlier tick's.
	firedEarlier      = 30 * time.Second
	firedAfterThat    = 10 * time.Second
	ownedWorkOfOneRun = 1
)

func (f *scheduleFleet) owed() []*store.ScheduleOccurrence {
	f.t.Helper()
	owing, err := f.store.OwedScheduleOccurrences()
	if err != nil {
		f.t.Fatal(err)
	}
	return owing
}

func (f *scheduleFleet) mustOweNothing(why string) {
	f.t.Helper()
	if owing := f.owed(); len(owing) != 0 {
		f.t.Fatalf("%s: still owed %+v", why, owing[0])
	}
}

// fireEarlier accounts for the schedule's window as a tick did that long ago, with
// that plan, and hands nothing out.
func (f *scheduleFleet) fireEarlier(ago time.Duration, planJSON string, targets int) {
	f.t.Helper()
	row, err := f.store.GetSchedule(scheduleTestID)
	if err != nil {
		f.t.Fatal(err)
	}
	// A window fires only on the plan the schedule holds (FIX-024), so a record
	// with another plan is seeded by holding that plan while it fires.
	savedPlan := row.OptionsJSON
	row.OptionsJSON = planJSON
	if err := f.store.UpsertSchedule(row); err != nil {
		f.t.Fatal(err)
	}
	firedAt := time.Now().Add(-ago).Unix()
	fired, err := f.store.FireSchedule(store.ScheduleFiring{
		ScheduleID: scheduleTestID, Baseline: row.LastRun, FiredAt: firedAt,
		ScheduledAt: firedAt, PlanJSON: planJSON, Targets: targets,
	})
	if err != nil || !fired {
		f.t.Fatalf("seeding a fired window: fired=%v err=%v", fired, err)
	}
	row.OptionsJSON, row.LastRun = savedPlan, firedAt
	if err := f.store.UpsertSchedule(row); err != nil {
		f.t.Fatal(err)
	}
}

// FIX-024. A tick decides on rows it read a moment earlier. What it then writes
// must still be true of the schedule as it is saved: these read a row, change the
// schedule as an operator would, and hand the tick the old copy.

func (f *scheduleFleet) readSchedule() *store.Schedule {
	f.t.Helper()
	row, err := f.store.GetSchedule(scheduleTestID)
	if err != nil {
		f.t.Fatal(err)
	}
	return row
}

func (f *scheduleFleet) saveOver(read *store.Schedule, change func(*Schedule)) {
	f.t.Helper()
	changed := scheduleFromRow(read)
	change(&changed)
	row, err := changed.toRow()
	if err != nil {
		f.t.Fatal(err)
	}
	if replaced, err := f.store.ReplaceSchedule(row, read); err != nil || !replaced {
		f.t.Fatalf("saving the changed schedule: replaced=%v err=%v", replaced, err)
	}
}

func TestADeletedScheduleIsNotBroughtBackByALateFirstEvaluation(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne})
	stale := f.readSchedule()
	stale.LastRun = 0 // as a schedule that has never been evaluated
	if err := f.store.UpsertSchedule(stale); err != nil {
		t.Fatal(err)
	}
	if err := f.store.DeleteSchedule(scheduleTestID); err != nil {
		t.Fatal(err)
	}

	f.start().fireIfDue(stale, time.Now())

	if rows, _ := f.store.ListSchedules(); len(rows) != 0 {
		t.Fatalf("the deleted schedule came back: %+v", rows[0])
	}
}

func TestAFirstEvaluationWritesOnlyTheTimes(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne})
	never := f.readSchedule()
	never.LastRun = 0
	if err := f.store.UpsertSchedule(never); err != nil {
		t.Fatal(err)
	}
	stale := f.readSchedule()
	f.saveOver(stale, func(sc *Schedule) { sc.Targets = []ScheduleTarget{{NodeID: scheduleNodeOne, ContainerName: "web"}} })
	retargeted := f.savedPlan()

	f.start().fireIfDue(stale, time.Now())

	after := f.readSchedule()
	if after.OptionsJSON != retargeted || after.LastRun != 0 {
		t.Fatalf("a stale first evaluation must leave the saved schedule alone: last_run=%d plan=%s", after.LastRun, after.OptionsJSON)
	}
	// The tick that reads the saved row sets its starting point.
	f.start().fireIfDue(after, time.Now())
	if again := f.readSchedule(); again.LastRun == 0 || again.OptionsJSON != retargeted {
		t.Errorf("the current row must get its starting point and keep its plan: %+v", again)
	}
}

func TestAStaleTickFiresNothingForAScheduleChangedSinceItWasRead(t *testing.T) {
	changes := map[string]func(*Schedule){
		"switched off": func(sc *Schedule) { sc.Enabled = false },
		"retargeted":   func(sc *Schedule) { sc.Targets = []ScheduleTarget{{NodeID: scheduleNodeOne, ContainerName: "web"}} },
	}
	for name, change := range changes {
		f := newScheduleFleet(t)
		f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
		f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne})
		stale := f.readSchedule()
		f.saveOver(stale, change)
		saved := f.readSchedule()

		f.start().fireIfDue(stale, time.Now())

		f.mustOweNothing(name + ": the old copy of the schedule must not fire")
		if after := f.readSchedule(); after.LastRun != saved.LastRun || after.OptionsJSON != saved.OptionsJSON || after.Enabled != saved.Enabled {
			t.Errorf("%s: the saved schedule changed: %+v", name, after)
		}
	}
}

func TestTheCurrentRowFiresOnceHoweverManyTicksHoldIt(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne})
	first, second := f.readSchedule(), f.readSchedule()
	server := f.start()

	server.fireIfDue(first, time.Now())
	server.fireIfDue(second, time.Now())

	if owing := f.owed(); len(owing) != 1 {
		t.Fatalf("one window is owed for one due schedule, got %d", len(owing))
	}
}

func (f *scheduleFleet) savedPlan() string {
	f.t.Helper()
	row, err := f.store.GetSchedule(scheduleTestID)
	if err != nil {
		f.t.Fatal(err)
	}
	return row.OptionsJSON
}

func (f *scheduleFleet) scheduleLogHas(text string) bool {
	f.t.Helper()
	lines, err := f.store.GetRunLog(scheduleOpsLog)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, line := range lines {
		if strings.Contains(line.Msg, text) {
			return true
		}
	}
	return false
}

// A window is recorded with the baseline: the instant it was due, however late it
// is caught up, the schedule as it stood, and a target for each of its targets.
func TestAFiredWindowIsRecordedAsTheInstantItWasDueWithItsPlan(t *testing.T) {
	f := newScheduleFleet(t)
	node := f.addNode(scheduleNodeOne, holdsFirstList, webContainer)
	oldest := f.saveDueSchedule(missedWindowAge, 3, ScheduleTarget{NodeID: scheduleNodeOne})
	s := f.start()

	f.tickUntilHeld(s, node)

	owing := f.owed()
	if len(owing) != 1 || len(owing[0].Owed) != 1 {
		t.Fatalf("one window owing its one target, got %+v", owing)
	}
	window := owing[0]
	if window.ScheduleID != scheduleTestID || window.ScheduledAt != oldest.Unix() || window.FiredAt != f.lastRun() {
		t.Errorf("the window is the oldest one missed (%d) and fired with the baseline (%d): %+v", oldest.Unix(), f.lastRun(), window)
	}
	if plan := plannedSchedule(window); plan.Name != "Nightly" || len(plan.Targets) != 1 || plan.Targets[0].NodeID != scheduleNodeOne {
		t.Errorf("the plan is the schedule as it stood: %+v", plan)
	}
	s.life.mu.Lock()
	running := s.life.active
	s.life.mu.Unlock()
	if running != ownedWorkOfOneRun {
		t.Errorf("a tick is owned work while it runs: %d counted", running)
	}
}

func TestNothingIsOwedOnceAWindowHasBeenHandedOut(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne})

	f.start().schedulerTick()

	f.mustHaveQueued("the window's backup is queued", webContainer.id)
	f.mustOweNothing("a window handed out in full leaves no record")
}

// One run catches a schedule up. A window that had not been handed out when the
// schedule's next window fired is covered by that one, not run beside it.
func TestAnOlderWindowStillOwedIsCoveredByTheNewerOne(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne})
	f.fireEarlier(firedEarlier, f.savedPlan(), 1)
	f.fireEarlier(firedAfterThat, f.savedPlan(), 1)

	f.start().schedulerTick()

	f.mustHaveQueued("two windows of one schedule are one backup of the container", webContainer.id)
	f.mustOweNothing("the older window is withdrawn and the newer one handed out")
	if !f.scheduleLogHas(coveredByNewerLine) {
		t.Error("the log should say that the older window was covered by the newer one")
	}
}

// A window an earlier tick or an earlier start left is announced when it is
// finished, since its backups start at a time no schedule names.
func TestAWindowLeftByAnEarlierStartSaysItIsBeingFinished(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne})
	f.fireEarlier(firedEarlier, f.savedPlan(), 1)

	f.start().schedulerTick()

	f.mustHaveQueued("the window is handed out", webContainer.id)
	if !f.scheduleLogHas(finishingWindowLine) {
		t.Error("the log should say that an earlier window is being finished")
	}
}

// A record whose plan cannot be read back names no target. It is closed with a
// warning; left alone it would be retried at every tick for good.
func TestAPlanThatCannotBeReadBackOwesNothing(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne})
	f.fireEarlier(firedEarlier, unreadablePlan, targetsOfABrokenPlan)

	f.start().schedulerTick()

	f.mustHaveQueued("nothing can be backed up for a target the plan does not hold")
	f.mustOweNothing("an unreadable plan is closed")
	if !f.scheduleLogHas(notInThePlanLine) {
		t.Error("the log should say that the target was not in the plan")
	}
}

// A target that comes to nothing — its container is gone — is settled like any
// other. It is not looked up again at every tick.
func TestATargetThatComesToNothingIsNotOwedAgain(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne, ContainerName: goneContainerName})

	f.start().schedulerTick()

	f.mustHaveQueued("a container that is gone is not backed up")
	f.mustOweNothing("a target that came to nothing is settled")
}

// A stack that is being backed up or restored when its window comes is skipped for
// that window, as it always was, and the window stops owing it.
func TestAStackThatIsBusyIsSkippedForItsWindow(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, shopWebService)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne, Stack: scheduleTestStack, Consistent: true})
	s := f.start()
	if !s.locks.acquireRestore(stackKey(scheduleNodeOne, scheduleTestStack, "")) {
		t.Fatal("the stack should be free to hold")
	}

	s.schedulerTick()

	if started := f.snapshotsStarted(); started != 0 {
		t.Fatalf("a busy stack's snapshot must not start, got %d", started)
	}
	f.mustOweNothing("a skipped stack is not owed by its window")
	if !f.scheduleLogHas(snapshotSkippedLine) {
		t.Error("the log should say that the snapshot was skipped")
	}
}

// While an owed snapshot is under way the window still owes it, and what the
// window also owed elsewhere has been handed out.
func TestAnOwedSnapshotStaysOwedWhileItIsUnderWay(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, shopWebService, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1,
		ScheduleTarget{NodeID: scheduleNodeOne, Stack: scheduleTestStack, Consistent: true},
		ScheduleTarget{NodeID: scheduleNodeOne, ContainerName: webContainer.name},
	)
	s := f.startDuringARotation()

	s.schedulerTick()

	f.mustHaveQueued("the container beside the stack is queued", webContainer.id)
	owing := f.owed()
	if len(owing) != 1 || len(owing[0].Owed) != 1 || owing[0].Owed[0].Position != 0 {
		t.Fatalf("only the snapshot is still owed, got %+v", owing)
	}
}
