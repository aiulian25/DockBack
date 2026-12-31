package backup

import (
	"context"
	"testing"
	"time"

	"dockback/internal/store"
)

const (
	importedPauseRow       = "op:app"
	longAfterAnyRetryIsDue = 365 * 24 * time.Hour
)

// engineOnARestoredCatalog is the hold tests' engine on a catalog an
// application restore has just put in place. The backup it came from recorded
// "app" as paused by an operation; that hold was released on the live catalog
// afterwards. The container is paused now, by somebody else, later.
func engineOnARestoredCatalog(t *testing.T) (*Engine, *fakeContainers) {
	t.Helper()
	e, fake, _ := holdEngine(t, map[string]map[string]any{"app": {"Running": true, "Paused": true, "StartedAt": priorStart}})
	pausedThen := func(catalog *store.Store) error {
		return catalog.AddWorkloadHold(store.WorkloadHold{
			ID: importedPauseRow, NodeID: "n1", ContainerID: "app", OpID: "op", Name: "app",
			Kind: holdKindPause, State: holdStateAcquired, PriorStartedAt: priorStart, CreatedAt: 1,
		})
	}
	releasedSince := func(catalog *store.Store) error { return catalog.DeleteWorkloadHold(importedPauseRow) }
	restored, err := store.TestOnlyRestoredCatalog(t.TempDir(), pausedThen, releasedSince)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { restored.Close() })
	e.Store = restored
	return e, fake
}

// CAT-B: the start after an application restore took the restored journal row
// for a hold of its own and unpaused a container that somebody had paused
// since the backup was taken.
func TestAStartDoesNotReleaseAContainerOnARestoredHoldRecord(t *testing.T) {
	e, fake := engineOnARestoredCatalog(t)
	if _, err := e.Store.HoldImportedOperations(); err != nil {
		t.Fatal(err)
	}

	e.ReconcileWorkloadHoldsAtStart(context.Background())
	e.ReconcileWorkloadHolds(context.Background(), time.Now().Add(longAfterAnyRetryIsDue))

	if len(fake.calls) != 0 {
		t.Errorf("the container was changed on the strength of a restored record: %v", fake.calls)
	}
	rows := listHolds(t, e)
	if len(rows) != 1 || !rows[0].NeedsOperator || rows[0].Outcome != store.ImportedHoldOutcome {
		t.Errorf("the record is %+v: it must stay, waiting for somebody, and say why", rows)
	}
}

func TestARestoredHoldRecordIsActedOnWhenSomebodyAsks(t *testing.T) {
	e, fake := engineOnARestoredCatalog(t)
	if _, err := e.Store.HoldImportedOperations(); err != nil {
		t.Fatal(err)
	}

	if err := e.RetryCleanup(context.Background(), importedPauseRow); err != nil {
		t.Fatalf("the retry somebody asked for failed: %v", err)
	}

	if len(fake.calls) != 1 || fake.calls[0] != "unpause app" {
		t.Errorf("the retry asked the node for %v", fake.calls)
	}
	if rows := listHolds(t, e); len(rows) != 0 {
		t.Errorf("the record is still there after the release: %+v", rows)
	}
}

// The control, and the defect as it was: with the restored journal not held,
// the start releases the container.
func TestTheSameRecordNotHeldIsReleasedByTheStart(t *testing.T) {
	e, fake := engineOnARestoredCatalog(t)

	e.ReconcileWorkloadHoldsAtStart(context.Background())

	if len(fake.calls) != 1 || fake.calls[0] != "unpause app" {
		t.Errorf("fixture: an unheld record should be released by the start, got %v", fake.calls)
	}
}
