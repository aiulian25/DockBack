package store

import "testing"

const (
	savedScheduleID   = "0123456789ab"
	savedOptions      = `{"name":"Nightly","time":"03:00"}`
	changedOptions    = `{"name":"Nightly","time":"04:00"}`
	renamedOptions    = `{"name":"Nightly, renamed","time":"03:00"}`
	lastRunOfTheSaved = int64(1_700_000_000)
	lastRunSinceRead  = int64(1_700_086_400)
)

func savedSchedule(options string) *Schedule {
	return &Schedule{ID: savedScheduleID, Cron: "0 3 * * *", OptionsJSON: options, Enabled: true, LastRun: lastRunOfTheSaved}
}

func mustGetSchedule(t *testing.T, st *Store) *Schedule {
	t.Helper()
	held, err := st.GetSchedule(savedScheduleID)
	if err != nil {
		t.Fatal(err)
	}
	return held
}

// SO-2: a create is not an overwrite.
func TestCreateScheduleNeverWritesOverTheOneThatIsThere(t *testing.T) {
	st := tStore(t)

	created, err := st.CreateSchedule(savedSchedule(savedOptions))
	if err != nil || !created {
		t.Fatalf("the first create: created=%v err=%v, want it written", created, err)
	}
	again, err := st.CreateSchedule(savedSchedule(changedOptions))
	if err != nil || again {
		t.Fatalf("a create under an id that is taken: created=%v err=%v, want nothing written and no error", again, err)
	}

	if held := mustGetSchedule(t, st); held.OptionsJSON != savedOptions {
		t.Errorf("the catalog holds %s, want what the first create wrote", held.OptionsJSON)
	}
}

// SO-4: a replace lands only on the schedule the caller read.
func TestReplaceScheduleWritesOnlyOverWhatWasRead(t *testing.T) {
	st := tStore(t)
	if err := st.UpsertSchedule(savedSchedule(savedOptions)); err != nil {
		t.Fatal(err)
	}
	read := mustGetSchedule(t, st)

	replaced, err := st.ReplaceSchedule(savedSchedule(changedOptions), read)
	if err != nil || !replaced {
		t.Fatalf("a replace over what was read: replaced=%v err=%v, want it written", replaced, err)
	}
	stale, err := st.ReplaceSchedule(savedSchedule(renamedOptions), read)
	if err != nil || stale {
		t.Fatalf("a replace over a copy that has since changed: replaced=%v err=%v, want nothing written and no error", stale, err)
	}

	if held := mustGetSchedule(t, st); held.OptionsJSON != changedOptions {
		t.Errorf("the catalog holds %s, want the first replace kept", held.OptionsJSON)
	}
}

func TestReplaceScheduleSeesAScheduleSwitchedOffAsChanged(t *testing.T) {
	st := tStore(t)
	if err := st.UpsertSchedule(savedSchedule(savedOptions)); err != nil {
		t.Fatal(err)
	}
	read := mustGetSchedule(t, st)
	switchedOff := savedSchedule(savedOptions)
	switchedOff.Enabled = false
	if err := st.UpsertSchedule(switchedOff); err != nil {
		t.Fatal(err)
	}

	replaced, err := st.ReplaceSchedule(savedSchedule(renamedOptions), read)

	if err != nil || replaced {
		t.Fatalf("replaced=%v err=%v, want nothing written", replaced, err)
	}
	if held := mustGetSchedule(t, st); held.Enabled {
		t.Error("the schedule is on again: the replace undid the switch")
	}
}

// When the schedule last ran belongs to the scheduler. A replace made from a copy
// read before a window fired must not put the earlier baseline back, or the
// window would fire a second time.
func TestReplaceScheduleLeavesTheLastRunAlone(t *testing.T) {
	st := tStore(t)
	if err := st.UpsertSchedule(savedSchedule(savedOptions)); err != nil {
		t.Fatal(err)
	}
	read := mustGetSchedule(t, st)
	ranSince := savedSchedule(savedOptions)
	ranSince.LastRun = lastRunSinceRead
	if err := st.UpsertSchedule(ranSince); err != nil {
		t.Fatal(err)
	}

	replaced, err := st.ReplaceSchedule(savedSchedule(changedOptions), read)

	if err != nil || !replaced {
		t.Fatalf("replaced=%v err=%v, want it written: only the last run moved", replaced, err)
	}
	if held := mustGetSchedule(t, st); held.LastRun != lastRunSinceRead || held.OptionsJSON != changedOptions {
		t.Errorf("the catalog holds last run %d and %s, want %d and the change", held.LastRun, held.OptionsJSON, lastRunSinceRead)
	}
}

func TestReplaceScheduleWritesNothingForAScheduleThatIsGone(t *testing.T) {
	st := tStore(t)
	if err := st.UpsertSchedule(savedSchedule(savedOptions)); err != nil {
		t.Fatal(err)
	}
	read := mustGetSchedule(t, st)
	if err := st.DeleteSchedule(savedScheduleID); err != nil {
		t.Fatal(err)
	}

	replaced, err := st.ReplaceSchedule(savedSchedule(changedOptions), read)

	if err != nil || replaced {
		t.Fatalf("replaced=%v err=%v, want nothing written", replaced, err)
	}
	if _, err := st.GetSchedule(savedScheduleID); err == nil {
		t.Error("the schedule that was deleted is back")
	}
}
