package store

import (
	"path/filepath"
	"testing"
)

func TestQueuedJobRoundTrip(t *testing.T) {
	st := tStore(t)
	rows := []QueuedJobRow{
		{ID: "j2", NodeID: "n1", NodeName: "Razer", OptsJSON: `{"NodeID":"n1"}`, Priority: 0, Seq: 2, NotBefore: 100},
		{ID: "j1", NodeID: "n1", NodeName: "Razer", OptsJSON: `{"NodeID":"n1"}`, Priority: 10, Seq: 1, NotBefore: 0},
	}
	for _, r := range rows {
		if err := st.SaveQueuedJob(r); err != nil {
			t.Fatalf("save %s: %v", r.ID, err)
		}
	}

	got, err := st.ListQueuedJobs()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d rows, want 2", len(got))
	}
	// Ordered by seq ascending.
	if got[0].ID != "j1" || got[1].ID != "j2" {
		t.Fatalf("order = %s,%s; want j1,j2 (by seq)", got[0].ID, got[1].ID)
	}
	if got[0].Priority != 10 || got[0].NodeName != "Razer" {
		t.Errorf("unexpected row: %+v", got[0])
	}

	// Delete is idempotent and removes only the named row.
	if err := st.DeleteQueuedJob("j1"); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteQueuedJob("j1"); err != nil {
		t.Fatalf("second delete should be a no-op, got %v", err)
	}
	got, _ = st.ListQueuedJobs()
	if len(got) != 1 || got[0].ID != "j2" {
		t.Fatalf("after delete: %+v", got)
	}
}

func TestSaveQueuedJobUpsert(t *testing.T) {
	st := tStore(t)
	_ = st.SaveQueuedJob(QueuedJobRow{ID: "j1", NodeID: "n1", NodeName: "a", OptsJSON: "{}", Seq: 1})
	if err := st.SaveQueuedJob(QueuedJobRow{ID: "j1", NodeID: "n2", NodeName: "b", OptsJSON: "{}", Seq: 5}); err != nil {
		t.Fatal(err)
	}
	got, _ := st.ListQueuedJobs()
	if len(got) != 1 {
		t.Fatalf("upsert should not duplicate, got %d", len(got))
	}
	if got[0].NodeID != "n2" || got[0].Seq != 5 {
		t.Fatalf("upsert did not replace: %+v", got[0])
	}
}

const (
	queuedForSchedule  = "nightly"
	queueFromBeforeSQL = `INSERT INTO queued_jobs(id, node_id, node_name, opts_json, priority, seq, not_before, created_at)
		VALUES('old', 'n1', 'node', '{}', 0, 1, 0, 1700000000)`
)

// SO-5: the schedule that queued a backup is kept with it, so the schedule can
// find it still waiting after a restart.
func TestQueuedJobKeepsTheScheduleItWasQueuedFor(t *testing.T) {
	st := tStore(t)
	for _, row := range []QueuedJobRow{
		{ID: "scheduled", NodeID: "n1", NodeName: "node", OptsJSON: "{}", Seq: 1, ScheduleID: queuedForSchedule},
		{ID: "by-hand", NodeID: "n1", NodeName: "node", OptsJSON: "{}", Seq: 2},
	} {
		if err := st.SaveQueuedJob(row); err != nil {
			t.Fatalf("save %s: %v", row.ID, err)
		}
	}

	got, err := st.ListQueuedJobs()
	if err != nil || len(got) != 2 {
		t.Fatalf("got %d rows, want 2 (%v)", len(got), err)
	}
	if got[0].ScheduleID != queuedForSchedule || got[1].ScheduleID != "" {
		t.Errorf("the schedules read back are %q and %q, want %q and none", got[0].ScheduleID, got[1].ScheduleID, queuedForSchedule)
	}
	for _, row := range got {
		if row.QueuedAt == 0 {
			t.Errorf("%s: the catalog did not say when it recorded the job", row.ID)
		}
	}
}

// A catalog made before the column existed gets it at the next start. What it
// already held reads as queued by no schedule.
func TestAQueueFromBeforeTheScheduleColumnIsReadAsUnscheduled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "before.db")
	before, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := before.db.Exec(`ALTER TABLE queued_jobs DROP COLUMN schedule_id`); err != nil {
		t.Fatalf("the catalog could not be put back to how it was before the column: %v", err)
	}
	if _, err := before.db.Exec(queueFromBeforeSQL); err != nil {
		t.Fatal(err)
	}
	before.Close()

	upgraded, err := Open(path)
	if err != nil {
		t.Fatalf("a catalog from before the column must open: %v", err)
	}
	defer upgraded.Close()

	got, err := upgraded.ListQueuedJobs()
	if err != nil || len(got) != 1 {
		t.Fatalf("got %d rows, want the one the catalog held (%v)", len(got), err)
	}
	if got[0].ID != "old" || got[0].ScheduleID != "" {
		t.Errorf("the row reads back as %+v, want it kept and queued by no schedule", got[0])
	}
	if err := upgraded.SaveQueuedJob(QueuedJobRow{ID: "new", NodeID: "n1", NodeName: "node", OptsJSON: "{}", Seq: 2, ScheduleID: queuedForSchedule}); err != nil {
		t.Fatalf("a scheduled backup could not be queued after the upgrade: %v", err)
	}
}
