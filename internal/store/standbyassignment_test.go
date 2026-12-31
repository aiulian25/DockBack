package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// FIX-025: a standby's result is proof about one fallback node.

const (
	standbySource = "n1"
	standbyTarget = "app"
	hostA         = "host-a"
	hostB         = "host-b"
	rehearsedAt   = int64(1_700_000_000)
	bootTook      = int64(1200)
)

func standbyOn(t *testing.T, st *Store, fallback string, intervalDays int) *Standby {
	t.Helper()
	if err := st.SetStandby(standbySource, standbyTarget, fallback, intervalDays); err != nil {
		t.Fatal(err)
	}
	assigned, err := st.GetStandby(standbySource, standbyTarget)
	if err != nil {
		t.Fatal(err)
	}
	return assigned
}

func mustRecord(t *testing.T, st *Store, rehearsed *Standby) {
	t.Helper()
	if recorded, err := st.RecordStandbyResult(rehearsed, true, bootTook, "ok", rehearsedAt); err != nil || !recorded {
		t.Fatalf("the result of the assignment that is set must be recorded: recorded=%v err=%v", recorded, err)
	}
}

func TestANewFallbackNodeDoesNotInheritTheOldOnesProof(t *testing.T) {
	st := tStore(t)
	mustRecord(t, st, standbyOn(t, st, hostA, 7))

	moved := standbyOn(t, st, hostB, 7)

	if moved.LastRun != 0 || moved.LastOK || moved.LastDetail != "" || moved.BootMs != 0 {
		t.Errorf("the new node has not been rehearsed: %+v", moved)
	}
}

func TestAChangeOfCadenceKeepsTheProof(t *testing.T) {
	st := tStore(t)
	first := standbyOn(t, st, hostA, 7)
	mustRecord(t, st, first)

	recadenced := standbyOn(t, st, hostA, 14)

	if recadenced.LastRun != rehearsedAt || !recadenced.LastOK || recadenced.BootMs != bootTook || recadenced.IntervalDays != 14 {
		t.Errorf("the same node at another cadence keeps its result: %+v", recadenced)
	}
	if recadenced.Assignment != first.Assignment {
		t.Error("a cadence change is not a new assignment")
	}
}

func TestARehearsalThatFinishesAfterItsAssignmentChangedIsNotRecorded(t *testing.T) {
	transitions := map[string]func(*Store){
		"moved to another node": func(st *Store) { standbyOn(t, st, hostB, 7) },
		"removed":               func(st *Store) { _ = st.DeleteStandby(standbySource, standbyTarget) },
		"removed and set up again on the same node": func(st *Store) {
			_ = st.DeleteStandby(standbySource, standbyTarget)
			standbyOn(t, st, hostA, 7)
		},
		"moved away and back": func(st *Store) {
			standbyOn(t, st, hostB, 7)
			standbyOn(t, st, hostA, 7)
		},
	}
	for name, change := range transitions {
		st := tStore(t)
		launched := standbyOn(t, st, hostA, 7)
		change(st)

		recorded, err := st.RecordStandbyResult(launched, true, bootTook, "ok", rehearsedAt)

		if err != nil || recorded {
			t.Errorf("%s: recorded=%v err=%v, want the late result ignored", name, recorded, err)
		}
		if now, err := st.GetStandby(standbySource, standbyTarget); err == nil && now.LastRun != 0 {
			t.Errorf("%s: the standby that is set now shows a result it never had: %+v", name, now)
		}
	}
}

// A catalog from before assignments were named: its results cannot be tied to
// the node now set, so they are set aside once, and stay recorded after that.
func TestResultsFromBeforeAssignmentsAreSetAsideOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "standby.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	standbyOn(t, st, hostA, 7)
	st.Close()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE standby SET assignment=0, last_run=?, last_ok=1, boot_ms=?, last_detail='ok'`, rehearsedAt, bootTook); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	historical, err := reopened.GetStandby(standbySource, standbyTarget)
	if err != nil {
		t.Fatal(err)
	}
	if historical.LastRun != 0 || historical.LastOK || historical.Assignment == 0 || historical.LastDetail != standbyProofPredatesBinding {
		t.Fatalf("an old result must read as not yet rehearsed, with the reason: %+v", historical)
	}
	mustRecord(t, reopened, historical)
	reopened.Close()

	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if kept, _ := again.GetStandby(standbySource, standbyTarget); kept.LastRun != rehearsedAt || !kept.LastOK {
		t.Errorf("a result recorded since must survive the next start: %+v", kept)
	}
}
