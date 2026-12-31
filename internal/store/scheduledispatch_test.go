package store

import (
	"path/filepath"
	"testing"
)

// DBC-011: the record of what a fired schedule window owes.

const (
	firedScheduleID   = "nightly"
	baselineBefore    = int64(100)
	windowDueAt       = int64(150)
	firedAtSecond     = int64(200)
	nextWindowAt      = int64(300)
	planAsItStood     = `{"name":"Nightly"}`
	twoTargets        = 2
	intentsTable      = "schedule_intents"
	queuedJobsTable   = "queued_jobs"
	occurrencesTable  = "schedule_occurrences"
	queuedOptionsJSON = "{}"
)

func scheduleAtBaseline(t *testing.T) *Store {
	t.Helper()
	st := tStore(t)
	if err := st.UpsertSchedule(&Schedule{ID: firedScheduleID, OptionsJSON: planAsItStood, Cron: "0 3 * * *", Enabled: true, LastRun: baselineBefore}); err != nil {
		t.Fatal(err)
	}
	return st
}

func theWindow() ScheduleFiring {
	return ScheduleFiring{
		ScheduleID: firedScheduleID, Baseline: baselineBefore, FiredAt: firedAtSecond, NextRun: nextWindowAt,
		ScheduledAt: windowDueAt, PlanJSON: planAsItStood, Targets: twoTargets,
	}
}

func mustFire(t *testing.T, st *Store) *ScheduleOccurrence {
	t.Helper()
	fired, err := st.FireSchedule(theWindow())
	if err != nil || !fired {
		t.Fatalf("the window should fire: fired=%v err=%v", fired, err)
	}
	owing := mustOwe(t, st)
	if len(owing) != 1 {
		t.Fatalf("one window should be owing, got %d", len(owing))
	}
	return owing[0]
}

func mustOwe(t *testing.T, st *Store) []*ScheduleOccurrence {
	t.Helper()
	owing, err := st.OwedScheduleOccurrences()
	if err != nil {
		t.Fatal(err)
	}
	return owing
}

func lastRunOf(t *testing.T, st *Store) int64 {
	t.Helper()
	schedule, err := st.GetSchedule(firedScheduleID)
	if err != nil {
		t.Fatal(err)
	}
	return schedule.LastRun
}

func rowsIn(t *testing.T, st *Store, table string) int {
	t.Helper()
	count := 0
	if err := st.db.QueryRow("SELECT COUNT(*) FROM " + quoteIdent(table)).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func dropTable(t *testing.T, st *Store, table string) {
	t.Helper()
	if _, err := st.db.Exec("DROP TABLE " + quoteIdent(table)); err != nil {
		t.Fatal(err)
	}
}

func queuedJob(id string) QueuedJobRow {
	return QueuedJobRow{ID: id, NodeID: "n1", NodeName: "node", OptsJSON: queuedOptionsJSON}
}

func TestFiringAScheduleMovesItsBaselineAndRecordsWhatTheWindowOwes(t *testing.T) {
	st := scheduleAtBaseline(t)

	window := mustFire(t, st)

	schedule, err := st.GetSchedule(firedScheduleID)
	if err != nil {
		t.Fatal(err)
	}
	if schedule.LastRun != firedAtSecond || schedule.NextRun != nextWindowAt || schedule.OptionsJSON != planAsItStood {
		t.Errorf("only the schedule's baseline and next run move: %+v", schedule)
	}
	if window.ScheduleID != firedScheduleID || window.ScheduledAt != windowDueAt || window.FiredAt != firedAtSecond || window.PlanJSON != planAsItStood {
		t.Errorf("the window is recorded as it fired: %+v", window)
	}
	want := []ScheduleIntent{{OccurrenceID: window.ID, Position: 0}, {OccurrenceID: window.ID, Position: 1}}
	if len(window.Owed) != len(want) || window.Owed[0] != want[0] || window.Owed[1] != want[1] {
		t.Errorf("the window owes each of its targets, in plan order: %+v", window.Owed)
	}
}

// Two starts that both found the window due fire it from the same baseline. Only
// the first accounts for it.
func TestAScheduleFiresOnceFromOneBaseline(t *testing.T) {
	st := scheduleAtBaseline(t)
	mustFire(t, st)

	again, err := st.FireSchedule(theWindow())

	if err != nil || again {
		t.Fatalf("the same baseline must not fire twice: fired=%v err=%v", again, err)
	}
	if owing := mustOwe(t, st); len(owing) != 1 || rowsIn(t, st, intentsTable) != twoTargets {
		t.Errorf("a window that did not fire records nothing: %d window(s), %d target(s)", len(owing), rowsIn(t, st, intentsTable))
	}
}

func TestAScheduleThatIsGoneDoesNotFire(t *testing.T) {
	st := tStore(t)

	fired, err := st.FireSchedule(theWindow())

	if err != nil || fired {
		t.Fatalf("no schedule holds the baseline: fired=%v err=%v", fired, err)
	}
	if rowsIn(t, st, occurrencesTable) != 0 {
		t.Error("nothing is recorded for a schedule that is gone")
	}
}

// The baseline and the record of what the window owes are one write. If the record
// cannot be made the window stays due.
func TestAWindowThatCannotBeRecordedStaysDue(t *testing.T) {
	st := scheduleAtBaseline(t)
	dropTable(t, st, intentsTable)

	fired, err := st.FireSchedule(theWindow())

	if err == nil || fired {
		t.Fatalf("the record could not be written: fired=%v err=%v", fired, err)
	}
	if lastRunOf(t, st) != baselineBefore {
		t.Error("the baseline must not move without the record of what the window owes")
	}
	if rowsIn(t, st, occurrencesTable) != 0 {
		t.Error("half a record must not be left behind")
	}
}

func TestSettlingATargetQueuesItsBackupsAndTakesItOffWhatIsOwed(t *testing.T) {
	st := scheduleAtBaseline(t)
	window := mustFire(t, st)
	first, second := window.Owed[0], window.Owed[1]

	settled, err := st.SettleScheduleIntent(first, []QueuedJobRow{queuedJob("j1"), queuedJob("j2")})

	if err != nil || !settled {
		t.Fatalf("an owed target is settled: settled=%v err=%v", settled, err)
	}
	if rowsIn(t, st, queuedJobsTable) != 2 {
		t.Errorf("its backups are queued: %d", rowsIn(t, st, queuedJobsTable))
	}
	if owing := mustOwe(t, st); len(owing) != 1 || len(owing[0].Owed) != 1 || owing[0].Owed[0] != second {
		t.Fatalf("the window owes only its other target: %+v", owing)
	}

	again, err := st.SettleScheduleIntent(first, []QueuedJobRow{queuedJob("j3")})

	if err != nil || again {
		t.Fatalf("a target is settled once: settled=%v err=%v", again, err)
	}
	if rowsIn(t, st, queuedJobsTable) != 2 {
		t.Errorf("a target that was not owed queues nothing: %d", rowsIn(t, st, queuedJobsTable))
	}

	last, err := st.SettleScheduleIntent(second, nil)

	if err != nil || !last {
		t.Fatalf("a target that came to nothing is settled with no backups: settled=%v err=%v", last, err)
	}
	if len(mustOwe(t, st)) != 0 || rowsIn(t, st, occurrencesTable) != 0 {
		t.Error("a window goes with the last target it owed")
	}
}

// Queueing a target's backups and taking it off what is owed are one write. If the
// backups cannot be queued the target is still owed.
func TestBackupsThatCannotBeQueuedLeaveTheirTargetOwed(t *testing.T) {
	st := scheduleAtBaseline(t)
	window := mustFire(t, st)
	dropTable(t, st, queuedJobsTable)

	settled, err := st.SettleScheduleIntent(window.Owed[0], []QueuedJobRow{queuedJob("j1")})

	if err == nil || settled {
		t.Fatalf("the backups could not be queued: settled=%v err=%v", settled, err)
	}
	if owing := mustOwe(t, st); len(owing) != 1 || len(owing[0].Owed) != twoTargets {
		t.Errorf("both targets are still owed: %+v", owing)
	}
}

// A catalog made before these tables existed gains them when it is next opened,
// and a schedule in it fires like any other.
func TestACatalogFromBeforeGainsTheRecordWhenItIsOpened(t *testing.T) {
	path := filepath.Join(t.TempDir(), "earlier.db")
	earlier, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := earlier.UpsertSchedule(&Schedule{ID: firedScheduleID, OptionsJSON: planAsItStood, Cron: "0 3 * * *", Enabled: true, LastRun: baselineBefore}); err != nil {
		t.Fatal(err)
	}
	dropTable(t, earlier, intentsTable)
	dropTable(t, earlier, occurrencesTable)
	if err := earlier.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { upgraded.Close() })

	window := mustFire(t, upgraded)
	if len(window.Owed) != twoTargets || lastRunOf(t, upgraded) != firedAtSecond {
		t.Errorf("the schedule fires on the upgraded catalog: %+v", window)
	}
}

// FIX-024: a window fires, and a starting point is set, only on the schedule as
// the tick read it.

const planSavedSince = `{"name":"Nightly","targets":[]}`

func TestAWindowDoesNotFireOnAScheduleSwitchedOffOrChangedSinceItWasRead(t *testing.T) {
	changes := map[string]Schedule{
		"switched off": {ID: firedScheduleID, OptionsJSON: planAsItStood, Cron: "0 3 * * *", Enabled: false, LastRun: baselineBefore},
		"saved since":  {ID: firedScheduleID, OptionsJSON: planSavedSince, Cron: "0 3 * * *", Enabled: true, LastRun: baselineBefore},
	}
	for name, saved := range changes {
		st := scheduleAtBaseline(t)
		if err := st.UpsertSchedule(&saved); err != nil {
			t.Fatal(err)
		}

		fired, err := st.FireSchedule(theWindow())

		if err != nil || fired {
			t.Errorf("%s: fired=%v err=%v, want nothing fired", name, fired, err)
		}
		if row, _ := st.GetSchedule(firedScheduleID); row.LastRun != baselineBefore {
			t.Errorf("%s: the baseline moved to %d", name, row.LastRun)
		}
		if owing := mustOwe(t, st); len(owing) != 0 {
			t.Errorf("%s: a window is owed", name)
		}
	}
}

func TestAStartingPointIsSetOnlyOnTheScheduleThatWasRead(t *testing.T) {
	st := tStore(t)
	read := &Schedule{ID: firedScheduleID, OptionsJSON: planAsItStood, Cron: "0 3 * * *", Enabled: true}

	if set, err := st.BaselineSchedule(read, firedAtSecond, nextWindowAt); err != nil || set {
		t.Fatalf("a schedule that is not in the catalog must not be created: set=%v err=%v", set, err)
	}
	if rows, _ := st.ListSchedules(); len(rows) != 0 {
		t.Fatal("a row was written for a schedule that does not exist")
	}

	if err := st.UpsertSchedule(read); err != nil {
		t.Fatal(err)
	}
	if set, err := st.BaselineSchedule(read, firedAtSecond, nextWindowAt); err != nil || !set {
		t.Fatalf("the schedule as read must get its starting point: set=%v err=%v", set, err)
	}
	row, _ := st.GetSchedule(firedScheduleID)
	if row.LastRun != firedAtSecond || row.NextRun != nextWindowAt || row.OptionsJSON != planAsItStood {
		t.Errorf("only the times change: %+v", row)
	}
	if set, _ := st.BaselineSchedule(read, firedAtSecond+1, nextWindowAt); set {
		t.Error("a schedule that already has a starting point must keep it")
	}
}
