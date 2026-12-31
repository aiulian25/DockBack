package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"dockback/internal/store"
)

// FIX-036. The early single schedule is imported once. Deleting the last named
// schedule leaves an empty list, and a start must not bring the old one back.

const legacyBaseline = "1750000000"

func withLegacySchedule(t *testing.T, st *store.Store) {
	t.Helper()
	legacy, _ := json.Marshal(Schedule{Enabled: true, Kind: "daily", Time: "03:00", Targets: []ScheduleTarget{{NodeID: "n1", Stack: "blog"}}})
	for key, value := range map[string]string{"schedule": string(legacy), "schedule.last_run": legacyBaseline} {
		if err := st.SetSetting(key, value); err != nil {
			t.Fatal(err)
		}
	}
}

func schedulesIn(t *testing.T, st *store.Store) []*store.Schedule {
	t.Helper()
	rows, err := st.ListSchedules()
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func deleteThroughTheHandler(t *testing.T, s *Server, id string) {
	t.Helper()
	request := httptest.NewRequest(http.MethodDelete, "/api/schedules/"+id, nil)
	request.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	s.handleDeleteSchedule(rec, request)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestTheLastDeletedScheduleDoesNotComeBackAtTheNextStart(t *testing.T) {
	st := testStore(t)
	s := &Server{store: st}
	withLegacySchedule(t, st)

	s.migrateSchedules()
	imported := schedulesIn(t, st)
	if len(imported) != 1 || imported[0].LastRun != 1750000000 || !imported[0].Enabled {
		t.Fatalf("the first start imports the schedule with its baseline: %+v", imported)
	}
	deleteThroughTheHandler(t, s, imported[0].ID)

	for start := 1; start <= 2; start++ {
		s.migrateSchedules()
		if rows := schedulesIn(t, st); len(rows) != 0 {
			t.Fatalf("start %d after the delete brought a schedule back: %+v", start, rows[0])
		}
	}
	if legacy, _ := st.GetSetting("schedule", ""); legacy == "" {
		t.Error("the early setting must stay readable for a rollback")
	}
}

// An install upgraded from a version that kept no record of the import, whose
// operator had already deleted the last schedule there.
func TestAnEmptyListLeftByAnEarlierDeleteIsNotRefilled(t *testing.T) {
	st := testStore(t)
	s := &Server{store: st}
	withLegacySchedule(t, st)
	if err := st.Audit("admin", scheduleDeleteAction, "Default", ""); err != nil {
		t.Fatal(err)
	}

	s.migrateSchedules()

	if rows := schedulesIn(t, st); len(rows) != 0 {
		t.Fatalf("schedules were deleted here before, so nothing is imported: %+v", rows[0])
	}
	if !st.LegacyScheduleSettled() {
		t.Error("the decision must be recorded, so it is made once")
	}
}

func TestAnInstallThatAlreadyHasNamedSchedulesIsRecordedAsDone(t *testing.T) {
	st := testStore(t)
	s := &Server{store: st}
	withLegacySchedule(t, st)
	scheduleFor(t, s, "nightly", true, ScheduleTarget{NodeID: "n1"})

	s.migrateSchedules()
	if rows := schedulesIn(t, st); len(rows) != 1 || rows[0].ID != "nightly" || !st.LegacyScheduleSettled() {
		t.Fatalf("nothing is imported beside existing schedules, and that is recorded: %+v", rows)
	}
	// Deleting it later, without an audit entry to go by, still brings nothing back.
	if err := st.DeleteSchedule("nightly"); err != nil {
		t.Fatal(err)
	}
	s.migrateSchedules()
	if rows := schedulesIn(t, st); len(rows) != 0 {
		t.Errorf("an emptied list stays empty: %+v", rows[0])
	}
}

// The import and its record are one transaction: a start whose write fails
// imports at the next one, and never twice.
func TestAnImportThatFailsIsTriedAgainAndNeverRepeated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := &Server{store: st}
	withLegacySchedule(t, st)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER refuse_the_record BEFORE INSERT ON settings WHEN NEW.key='schedules.legacy_settled' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`); err != nil {
		t.Fatal(err)
	}

	s.migrateSchedules()
	if rows := schedulesIn(t, st); len(rows) != 0 || st.LegacyScheduleSettled() {
		t.Fatalf("a failed record must take the import back with it: %d schedule(s)", len(rows))
	}

	if _, err := raw.Exec(`DROP TRIGGER refuse_the_record`); err != nil {
		t.Fatal(err)
	}
	s.migrateSchedules()
	s.migrateSchedules()
	if rows := schedulesIn(t, st); len(rows) != 1 {
		t.Fatalf("the next start imports it, once: %d schedule(s)", len(rows))
	}
}

func TestWithNoEarlyScheduleNothingIsRecordedSoALaterOneCanStillBeImported(t *testing.T) {
	st := testStore(t)
	s := &Server{store: st}

	s.migrateSchedules()
	if st.LegacyScheduleSettled() || len(schedulesIn(t, st)) != 0 {
		t.Fatal("nothing to import and nothing to record")
	}
	// A rollback to an early version sets a schedule there; the way back imports it.
	withLegacySchedule(t, st)
	s.migrateSchedules()
	if rows := schedulesIn(t, st); len(rows) != 1 {
		t.Errorf("a schedule set after a rollback is imported: %d", len(rows))
	}
}
