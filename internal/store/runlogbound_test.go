package store

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

// Every run's log is kept within RunLogCeiling lines, whatever else is being
// logged at the same time. The trim used to be driven by one counter shared by
// all logs, so a log that never happened to write the 256th line was never
// trimmed.

func appendLines(t *testing.T, catalog *Store, id string, from, count int) {
	t.Helper()
	for line := from; line < from+count; line++ {
		if err := catalog.AppendRunLog(id, "INFO", fmt.Sprintf("%s line %d", id, line)); err != nil {
			t.Fatalf("append %d to %s: %v", line, id, err)
		}
	}
}

// withinTheBound checks a log holds the newest lines, in order, with their own
// sequence numbers, and no more than the ceiling. written is how many lines the
// log was given in all.
func withinTheBound(t *testing.T, catalog *Store, id string, written int) {
	t.Helper()
	lines, err := catalog.GetRunLog(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) > RunLogCeiling {
		t.Fatalf("%s holds %d lines, over the ceiling of %d", id, len(lines), RunLogCeiling)
	}
	if want := min(written, RunLogKeep); len(lines) < want {
		t.Fatalf("%s holds %d lines, fewer than the %d it must keep", id, len(lines), want)
	}
	for index := 1; index < len(lines); index++ {
		if lines[index].Seq != lines[index-1].Seq+1 {
			t.Fatalf("%s: line %d follows line %d", id, lines[index].Seq, lines[index-1].Seq)
		}
	}
	newest := lines[len(lines)-1]
	if newest.Seq != int64(written) || newest.Msg != fmt.Sprintf("%s line %d", id, written-1) {
		t.Fatalf("%s: the newest line is %+v, want number %d", id, newest, written)
	}
}

// The audit's case: two runs logging in strict alternation.
func TestTwoRunsLoggingInTurnBothStayWithinTheBound(t *testing.T) {
	catalog := tStore(t)
	const pairs = 4096
	for line := 0; line < pairs; line++ {
		appendLines(t, catalog, "run-a", line, 1)
		appendLines(t, catalog, "run-b", line, 1)
	}
	withinTheBound(t, catalog, "run-a", pairs)
	withinTheBound(t, catalog, "run-b", pairs)
}

func TestAnOperationsLogBesideARunStaysWithinTheBound(t *testing.T) {
	catalog := tStore(t)
	const lines = 3000
	for line := 0; line < lines; line++ {
		appendLines(t, catalog, "ops:schedule", line, 1)
		appendLines(t, catalog, "run-a", line, 1)
		appendLines(t, catalog, "ops:queue", line, 1)
	}
	for _, id := range []string{"ops:schedule", "ops:queue", "run-a"} {
		withinTheBound(t, catalog, id, lines)
	}
}

func TestALongSingleRunStaysWithinTheBound(t *testing.T) {
	catalog := tStore(t)
	const lines = 10_000
	appendLines(t, catalog, "long-run", 0, lines)
	withinTheBound(t, catalog, "long-run", lines)
}

func TestAShortRunKeepsEveryLine(t *testing.T) {
	catalog := tStore(t)
	appendLines(t, catalog, "short-run", 0, 300)
	lines, _ := catalog.GetRunLog("short-run")
	if len(lines) != 300 || lines[0].Seq != 1 {
		t.Fatalf("a short log lost lines: %d kept, first is number %d", len(lines), lines[0].Seq)
	}
}

// The process stops part-way through a run and the run carries on afterwards.
func TestARunInterruptedByARestartStaysWithinTheBound(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.db")
	catalog, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	appendLines(t, catalog, "run-a", 0, 2100)
	if err := catalog.Close(); err != nil {
		t.Fatal(err)
	}
	catalog, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()

	appendLines(t, catalog, "run-a", 2100, 2100)

	withinTheBound(t, catalog, "run-a", 4200)
}

func TestConcurrentAppendsStayWithinTheBoundAndKeepEveryNumberOnce(t *testing.T) {
	catalog := tStore(t)
	const writers, each = 8, 600
	var finished sync.WaitGroup
	failures := make(chan error, writers*each)
	for writer := 0; writer < writers; writer++ {
		finished.Add(1)
		go func() {
			defer finished.Done()
			for line := 0; line < each; line++ {
				if err := catalog.AppendRunLog("shared-run", "INFO", "x"); err != nil {
					failures <- err
				}
			}
		}()
	}
	finished.Wait()
	close(failures)
	for err := range failures {
		t.Fatalf("an append failed: %v", err)
	}
	lines, err := catalog.GetRunLog("shared-run")
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) > RunLogCeiling || len(lines) < RunLogKeep {
		t.Fatalf("%d lines kept", len(lines))
	}
	if newest := lines[len(lines)-1].Seq; newest != writers*each {
		t.Fatalf("the newest line is number %d of %d written", newest, writers*each)
	}
	for index := 1; index < len(lines); index++ {
		if lines[index].Seq != lines[index-1].Seq+1 {
			t.Fatalf("line %d follows line %d", lines[index].Seq, lines[index-1].Seq)
		}
	}
}

func TestDeletingABackupRemovesItsBoundedLogOnly(t *testing.T) {
	catalog := tStore(t)
	appendLines(t, catalog, "b1", 0, 2600)
	appendLines(t, catalog, "b2", 0, 2600)

	if err := catalog.DeleteBackup("b1"); err != nil {
		t.Fatal(err)
	}

	if lines, _ := catalog.GetRunLog("b1"); len(lines) != 0 {
		t.Fatalf("the deleted backup's log holds %d lines", len(lines))
	}
	withinTheBound(t, catalog, "b2", 2600)
}

// oversizedLog writes a log the way the old trim could leave one: far over the
// ceiling and no longer being written to.
func oversizedLog(t *testing.T, catalog *Store, id string, lines int) {
	t.Helper()
	tx, err := catalog.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for line := 1; line <= lines; line++ {
		if _, err := tx.Exec(`INSERT INTO run_logs(backup_id, seq, ts, level, msg) VALUES(?,?,?,?,?)`, id, line, 1, "INFO", fmt.Sprintf("%s line %d", id, line-1)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestLogsThatOutgrewTheBoundBeforeAreTrimmedAFewAtATime(t *testing.T) {
	catalog := tStore(t)
	oversized := []string{"old-a", "old-b", "old-c"}
	for _, id := range oversized {
		oversizedLog(t, catalog, id, 5000)
	}
	appendLines(t, catalog, "fine", 0, 100)

	firstPass, err := catalog.TrimOversizedRunLogs(2)
	if err != nil || firstPass != 2 {
		t.Fatalf("the first pass trimmed %d of a limit of 2: %v", firstPass, err)
	}
	secondPass, err := catalog.TrimOversizedRunLogs(2)
	if err != nil || secondPass != 1 {
		t.Fatalf("the second pass trimmed %d, one was left: %v", secondPass, err)
	}
	thirdPass, err := catalog.TrimOversizedRunLogs(2)
	if err != nil || thirdPass != 0 {
		t.Fatalf("nothing is oversized any more, a pass trimmed %d: %v", thirdPass, err)
	}

	for _, id := range oversized {
		withinTheBound(t, catalog, id, 5000)
	}
	if lines, _ := catalog.GetRunLog("fine"); len(lines) != 100 {
		t.Fatalf("a log within the bound lost lines: %d", len(lines))
	}
}
