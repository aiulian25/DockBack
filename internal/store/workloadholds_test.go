package store

import (
	"errors"
	"path/filepath"
	"testing"
)

const (
	heldRowID     = "op:c1"
	laterAttempt  = int64(1_800_000_000)
	firstOutcome  = "its node did not answer"
	secondOutcome = "it is still held (pause) and could not be released"
)

func heldRow() WorkloadHold {
	return WorkloadHold{ID: heldRowID, NodeID: "n1", ContainerID: "c1", OpID: "op", Name: "app", Kind: "pause", State: "intent", PriorStartedAt: "2026-11-01T10:00:00Z", CreatedAt: 100}
}

// DBC-003: a hold that could not be undone keeps what was found, how often it was
// tried and when it is due again, next to who took it.
func TestAHoldKeepsWhatBecameOfUndoingIt(t *testing.T) {
	st := testStore(t)
	if err := st.AddWorkloadHold(heldRow()); err != nil {
		t.Fatal(err)
	}
	if err := st.SetWorkloadHoldState(heldRowID, "acquired"); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordWorkloadHoldAttempt(heldRowID, firstOutcome, laterAttempt, false); err != nil {
		t.Fatal(err)
	}

	waiting, err := st.GetWorkloadHold(heldRowID)
	if err != nil {
		t.Fatal(err)
	}
	want := heldRow()
	want.State, want.Attempts, want.Outcome, want.NextAttemptAt = "acquired", 1, firstOutcome, laterAttempt
	if waiting != want {
		t.Errorf("row = %+v, want %+v", waiting, want)
	}

	if err := st.RecordWorkloadHoldAttempt(heldRowID, secondOutcome, 0, true); err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListWorkloadHolds()
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	if given := rows[0]; given.Attempts != 2 || given.Outcome != secondOutcome || given.NextAttemptAt != 0 || !given.NeedsOperator {
		t.Errorf("row = %+v", given)
	}
}

func TestAHoldThatIsNotOnRecordIsNotFound(t *testing.T) {
	st := testStore(t)
	if _, err := st.GetWorkloadHold("never-there"); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v", err)
	}
	if err := st.AddWorkloadHold(heldRow()); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteWorkloadHold(heldRowID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetWorkloadHold(heldRowID); !errors.Is(err, ErrNotFound) {
		t.Errorf("after deleting it: %v", err)
	}
}

// The journal as it was before DBC-003, with a hold a previous version left in it.
const journalBeforeOutcomes = `
DROP TABLE workload_holds;
CREATE TABLE workload_holds (
  id               TEXT PRIMARY KEY,
  node_id          TEXT NOT NULL,
  container_id     TEXT NOT NULL DEFAULT '',
  name             TEXT NOT NULL DEFAULT '',
  kind             TEXT NOT NULL,
  state            TEXT NOT NULL,
  prior_started_at TEXT NOT NULL DEFAULT '',
  detail           TEXT NOT NULL DEFAULT '',
  created_at       INTEGER NOT NULL
);
INSERT INTO workload_holds (id, node_id, container_id, name, kind, state, created_at)
VALUES ('old-op:c1', 'n1', 'c1', 'app', 'stop', 'acquired', 50);`

// An upgrade must not lose a hold the previous version left: it reads as never
// tried, so the first reconcile after the upgrade takes it up, and it names the
// operation its id was built from.
func TestAJournalFromBeforeOutcomesReadsAsNeverTried(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	before, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := before.db.Exec(journalBeforeOutcomes); err != nil {
		t.Fatal(err)
	}
	if err := before.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { upgraded.Close() })

	left, err := upgraded.GetWorkloadHold("old-op:c1")
	if err != nil {
		t.Fatal(err)
	}
	want := WorkloadHold{ID: "old-op:c1", NodeID: "n1", ContainerID: "c1", OpID: "old-op", Name: "app", Kind: "stop", State: "acquired", CreatedAt: 50}
	if left != want {
		t.Errorf("row = %+v, want %+v", left, want)
	}
	if err := upgraded.RecordWorkloadHoldAttempt("old-op:c1", firstOutcome, laterAttempt, false); err != nil {
		t.Errorf("an upgraded row must take an outcome: %v", err)
	}
}
