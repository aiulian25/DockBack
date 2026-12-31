package backup

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A delete first asks which incremental backups are built on the one being
// deleted. Records whose parents lead back into themselves used to keep that
// question from ever being answered: the delete, and the backup's detail page,
// hung. Now the question ends, and a delete is refused, because what depends on
// the backup cannot be established.

func deleteWithin(t *testing.T, e *Engine, id string) (BackupDeletion, error) {
	t.Helper()
	row, err := e.Store.GetBackup(id)
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		deletion BackupDeletion
		err      error
	}
	done := make(chan outcome, 1)
	go func() {
		deletion, err := e.DeleteBackup(context.Background(), row)
		done <- outcome{deletion, err}
	}()
	select {
	case result := <-done:
		return result.deletion, result.err
	case <-time.After(10 * time.Second):
		t.Fatal("the delete did not come back")
		return BackupDeletion{}, nil
	}
}

func TestABackupInALoopingChainIsNotDeleted(t *testing.T) {
	cases := map[string][]floorRow{
		"two backups that are each other's parent": {
			{id: "loop-a", verified: rowVerified, parent: "loop-b", manifest: isIncremental},
			{id: "loop-b", verified: rowVerified, parent: "loop-a", manifest: isIncremental}},
		"a backup that is its own parent": {
			{id: "loop-a", verified: rowVerified, parent: "loop-a", manifest: isIncremental}},
	}
	for name, rows := range cases {
		t.Run(name, func(t *testing.T) {
			e := floorCatalog(t, rows...)

			deletion, err := deleteWithin(t, e, "loop-a")

			if !errors.Is(err, ErrChainLoop) {
				t.Fatalf("want the delete refused because the chain loops, got %v", err)
			}
			if deletion.Removed {
				t.Fatal("a backup was removed although its dependents could not be established")
			}
			want := []string{}
			for _, row := range rows {
				want = append(want, row.id)
			}
			expectCatalog(t, e, want...)
		})
	}
}

// A loop among other backups of the same target does not block the delete of a
// backup whose own chain is sound.
func TestASoundBackupIsStillDeletedBesideALoop(t *testing.T) {
	e := floorCatalog(t,
		floorRow{id: "full", verified: rowVerified},
		floorRow{id: "delta", verified: rowVerified, parent: "full", manifest: isIncremental},
		floorRow{id: "loop-a", verified: rowVerified, parent: "loop-b", manifest: isIncremental},
		floorRow{id: "loop-b", verified: rowVerified, parent: "loop-a", manifest: isIncremental})

	var depended *DependentsError
	if _, err := deleteWithin(t, e, "full"); !errors.As(err, &depended) || len(depended.IDs) != 1 || depended.IDs[0] != "delta" {
		t.Fatalf("the baseline of a delta must be refused for that reason, got %v", err)
	}
	if _, err := deleteWithin(t, e, "delta"); err != nil {
		t.Fatalf("a leaf of a sound chain: %v", err)
	}
	expectCatalog(t, e, "full", "loop-a", "loop-b")
}
