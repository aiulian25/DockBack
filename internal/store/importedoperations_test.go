package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

const (
	importedJobID     = "job-from-the-backup"
	laterJobID        = "job-queued-after"
	importedHoldID    = "op:app"
	dropHeldColumn    = `ALTER TABLE queued_jobs DROP COLUMN held`
	dropNeedsOperator = `ALTER TABLE workload_holds DROP COLUMN needs_operator`
)

func queuedJobRow(id string) QueuedJobRow {
	return QueuedJobRow{ID: id, NodeID: "n1", NodeName: "node-one", OptsJSON: `{"ContainerID":"app"}`, Seq: 1}
}

func seedQueueAndHold(catalog *Store) error {
	if err := catalog.SaveQueuedJob(queuedJobRow(importedJobID)); err != nil {
		return err
	}
	return catalog.AddWorkloadHold(WorkloadHold{ID: importedHoldID, NodeID: "n1", ContainerID: "app", OpID: "op", Name: "app", Kind: "pause", State: "acquired", CreatedAt: 1})
}

// What happened after the backup was taken: the queued backup ran and the hold
// was released, so the live catalog holds neither.
func bothSettledSince(catalog *Store) error {
	if err := catalog.DeleteQueuedJob(importedJobID); err != nil {
		return err
	}
	return catalog.DeleteWorkloadHold(importedHoldID)
}

func nothingSince(*Store) error { return nil }

func restoredCatalog(t *testing.T) *Store {
	t.Helper()
	catalog, err := TestOnlyRestoredCatalog(t.TempDir(), seedQueueAndHold, bothSettledSince)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { catalog.Close() })
	return catalog
}

func queuedIDs(jobs []*QueuedJobRow) []string {
	ids := []string{}
	for _, job := range jobs {
		ids = append(ids, job.ID)
	}
	return ids
}

func queueOf(t *testing.T, catalog *Store) (mayStart, held []string) {
	t.Helper()
	starting, err := catalog.ListQueuedJobs()
	if err != nil {
		t.Fatal(err)
	}
	waiting, err := catalog.ListHeldQueuedJobs()
	if err != nil {
		t.Fatal(err)
	}
	return queuedIDs(starting), queuedIDs(waiting)
}

// CAT-B: a restored application backup brought back a queued job and a hold
// that had both been settled since, and the next start resumed the one and
// could release a container on the strength of the other.
func TestARestoredCatalogsQueueAndJournalAreHeldForReview(t *testing.T) {
	catalog := restoredCatalog(t)

	held, err := catalog.HoldImportedOperations()
	if err != nil {
		t.Fatal(err)
	}
	if held.QueuedJobs != 1 || held.Holds != 1 || !held.Any() {
		t.Fatalf("held %+v, not one job and one hold", held)
	}
	mayStart, waiting := queueOf(t, catalog)
	if len(mayStart) != 0 || len(waiting) != 1 || waiting[0] != importedJobID {
		t.Errorf("may start %v, held %v", mayStart, waiting)
	}
	hold, err := catalog.GetWorkloadHold(importedHoldID)
	if err != nil {
		t.Fatal(err)
	}
	if !hold.NeedsOperator || hold.Outcome != ImportedHoldOutcome {
		t.Errorf("the journal row is %+v: it must wait for somebody and say why", hold)
	}
}

func TestHoldingImportedOperationsHappensOnce(t *testing.T) {
	catalog := restoredCatalog(t)
	if _, err := catalog.HoldImportedOperations(); err != nil {
		t.Fatal(err)
	}
	if err := catalog.SaveQueuedJob(queuedJobRow(laterJobID)); err != nil {
		t.Fatal(err)
	}

	again, err := catalog.HoldImportedOperations()
	if err != nil {
		t.Fatal(err)
	}
	if again.Any() {
		t.Errorf("a later start held %+v: work queued since the restore is not the backup's", again)
	}
	mayStart, waiting := queueOf(t, catalog)
	if len(mayStart) != 1 || mayStart[0] != laterJobID || len(waiting) != 1 {
		t.Errorf("may start %v, held %v", mayStart, waiting)
	}
}

// An ordinary restart, with no restore in between, replays as it always did.
func TestACatalogThatWasNotRestoredHoldsNothing(t *testing.T) {
	catalog, err := Open(filepath.Join(t.TempDir(), "plain.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { catalog.Close() })
	if err := seedQueueAndHold(catalog); err != nil {
		t.Fatal(err)
	}

	held, err := catalog.HoldImportedOperations()
	if err != nil || held.Any() {
		t.Fatalf("held %+v, %v", held, err)
	}
	mayStart, waiting := queueOf(t, catalog)
	if len(mayStart) != 1 || len(waiting) != 0 {
		t.Errorf("may start %v, held %v", mayStart, waiting)
	}
	hold, err := catalog.GetWorkloadHold(importedHoldID)
	if err != nil || hold.NeedsOperator || hold.Outcome != "" {
		t.Errorf("the journal row was changed: %+v %v", hold, err)
	}
}

func TestAHeldJobStartsOrGoesOnceAndOnlyWhenAsked(t *testing.T) {
	catalog := restoredCatalog(t)
	if _, err := catalog.HoldImportedOperations(); err != nil {
		t.Fatal(err)
	}

	released, err := catalog.ReleaseHeldQueuedJob(importedJobID)
	if err != nil || released.ID != importedJobID {
		t.Fatalf("released %+v, %v", released, err)
	}
	if mayStart, waiting := queueOf(t, catalog); len(mayStart) != 1 || len(waiting) != 0 {
		t.Errorf("after the release: may start %v, held %v", mayStart, waiting)
	}
	if _, err := catalog.ReleaseHeldQueuedJob(importedJobID); !errors.Is(err, ErrNotFound) {
		t.Errorf("a second release answered %v", err)
	}
	if _, err := catalog.DismissHeldQueuedJob(importedJobID); !errors.Is(err, ErrNotFound) {
		t.Errorf("a job that may start was dismissed as a held one: %v", err)
	}
	if mayStart, _ := queueOf(t, catalog); len(mayStart) != 1 {
		t.Errorf("the refused dismissal removed the job: %v", mayStart)
	}
}

func TestADismissedHeldJobIsGone(t *testing.T) {
	catalog := restoredCatalog(t)
	if _, err := catalog.HoldImportedOperations(); err != nil {
		t.Fatal(err)
	}

	dismissed, err := catalog.DismissHeldQueuedJob(importedJobID)
	if err != nil || dismissed.ID != importedJobID {
		t.Fatalf("dismissed %+v, %v", dismissed, err)
	}
	if mayStart, waiting := queueOf(t, catalog); len(mayStart) != 0 || len(waiting) != 0 {
		t.Errorf("may start %v, held %v", mayStart, waiting)
	}
	if _, err := catalog.DismissHeldQueuedJob(importedJobID); !errors.Is(err, ErrNotFound) {
		t.Errorf("a second dismissal answered %v", err)
	}
}

// A backup taken by a version from before these columns existed is marked in
// its settings, which every version has, and held once this version has opened
// it and added the columns.
func TestABackupFromBeforeTheseColumnsIsHeldToo(t *testing.T) {
	dataDir := t.TempDir()
	olderShape := func(catalog *Store) error {
		if err := seedQueueAndHold(catalog); err != nil {
			return err
		}
		for _, change := range []string{dropHeldColumn, dropNeedsOperator} {
			if _, err := catalog.db.Exec(change); err != nil {
				return err
			}
		}
		return nil
	}
	catalog, err := TestOnlyRestoredCatalog(dataDir, olderShape, nothingSince)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { catalog.Close() })

	held, err := catalog.HoldImportedOperations()
	if err != nil || held.QueuedJobs != 1 || held.Holds != 1 {
		t.Fatalf("held %+v, %v", held, err)
	}
}

func TestTheMarkerIsWrittenBeforeTheCatalogIsPutInPlace(t *testing.T) {
	dataDir := t.TempDir()
	catalog, err := TestOnlyRestoredCatalog(dataDir, seedQueueAndHold, bothSettledSince)
	if err != nil {
		t.Fatal(err)
	}
	if err := catalog.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", filepath.Join(dataDir, liveDBName))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var markedAt string
	if err := raw.QueryRow(`SELECT value FROM settings WHERE key=?`, importedOperationsSetting).Scan(&markedAt); err != nil || markedAt == "" {
		t.Errorf("the catalog a restore put in place carries no marker: %q %v", markedAt, err)
	}
}
