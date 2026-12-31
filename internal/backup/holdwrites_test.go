package backup

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"dockback/internal/storage"
	"dockback/internal/store"
)

// FIX-107. A tripwire hold is recorded on the flagged backup, in the same write
// that lists it, and again as a setting. Either holds retention, so a failed
// second write cannot quietly let pruning resume, and the hold is cleared as one
// unit or not at all.

const (
	holdNode    = "n1"
	heldTarget  = "held-app"
	freeTarget  = "free-app"
	holdReason  = "97% changed in a single run"
	holdCatalog = "hold.db"
)

// rejectWrites makes the catalog refuse one kind of write, from a second
// connection, the way a full disk or a damaged table would.
func rejectWrites(t *testing.T, path, trigger string) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(trigger); err != nil {
		t.Fatal(err)
	}
}

const (
	rejectHoldNotes     = `CREATE TRIGGER reject_hold BEFORE INSERT ON settings WHEN NEW.key LIKE 'retention.hold.%' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`
	rejectHoldRemoval   = `CREATE TRIGGER reject_unhold BEFORE DELETE ON settings WHEN OLD.key LIKE 'retention.hold.%' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`
	rejectSuspectResets = `CREATE TRIGGER reject_reset BEFORE UPDATE OF suspect ON backups WHEN NEW.suspect = '' AND OLD.suspect <> '' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`
)

// holdEngine is a catalog with three finished backups of each target and a
// policy that keeps one, so anything not held has two to prune.
func tripwireHoldEngine(t *testing.T) (*Engine, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), holdCatalog)
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	local, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &Engine{Store: st, Storage: local, Log: func(string, string, string) {}}
	t.Cleanup(func() { e.Store.Close() })
	setGenerations(t, e, "1")
	for generation := 0; generation < 3; generation++ {
		for _, target := range []string{heldTarget, freeTarget} {
			b := &store.Backup{ID: fmt.Sprintf("%s-%d", target, generation), NodeID: holdNode, TargetName: target, Status: "running", CreatedAt: int64(1000 + generation)}
			if err := st.CreateBackup(b); err != nil {
				t.Fatal(err)
			}
			if err := st.PublishBackupCapture(b.ID, store.BackupCapture{ManifestJSON: "{}"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	return e, path
}

func backupsOf(t *testing.T, e *Engine, target string) int {
	t.Helper()
	list, err := e.Store.ListBackupsForTarget(holdNode, target, 100)
	if err != nil {
		t.Fatal(err)
	}
	return len(list)
}

// flaggedCapture publishes one more backup of the held target as the tripwire
// would, then notes the hold.
func flaggedCapture(t *testing.T, e *Engine) {
	t.Helper()
	b := &store.Backup{ID: heldTarget + "-flagged", NodeID: holdNode, TargetName: heldTarget, Status: "running", CreatedAt: 2000}
	if err := e.Store.CreateBackup(b); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PublishBackupCapture(b.ID, store.BackupCapture{ManifestJSON: "{}", Suspect: holdReason}); err != nil {
		t.Fatal(err)
	}
	e.noteRetentionHold(b.ID, holdNode, heldTarget, holdReason)
}

func TestAFlaggedBackupHoldsRetentionEvenWhenTheHoldNoteIsNotSaved(t *testing.T) {
	e, path := tripwireHoldEngine(t)
	rejectWrites(t, path, rejectHoldNotes)
	var logged []string
	e.Log = func(_, level, message string) { logged = append(logged, level+" "+message) }

	flaggedCapture(t, e)

	if noted, _ := e.Store.GetSetting(RetentionHoldKey(holdNode, heldTarget), ""); noted != "" {
		t.Fatalf("the hold note was meant to be refused, but %q was saved", noted)
	}
	if !strings.Contains(strings.Join(logged, "\n"), "ERR The retention hold for "+heldTarget+" could not be noted") {
		t.Errorf("a hold note that was not saved must be reported: %v", logged)
	}
	if reason, err := e.RetentionHoldReason(holdNode, heldTarget); err != nil || reason != holdReason {
		t.Errorf("the flagged backup must still give the hold and its reason: %q %v", reason, err)
	}

	e.PruneAll(context.Background())
	if got := backupsOf(t, e, heldTarget); got != 4 {
		t.Errorf("the held target was pruned to %d backups, want all 4 kept", got)
	}
	if got := backupsOf(t, e, freeTarget); got != 1 {
		t.Errorf("an unrelated target must still prune: %d backups left, want 1", got)
	}

	// The same after a restart: the hold is in the catalog, not in memory.
	e.Store.Close()
	reopened, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	e.Store = reopened
	e.PruneAll(context.Background())
	if got := backupsOf(t, e, heldTarget); got != 4 {
		t.Errorf("after a restart the held target was pruned to %d backups", got)
	}
}

func TestAHoldIsClearedWhollyOrNotAtAll(t *testing.T) {
	for name, failure := range map[string]string{"the hold note cannot be removed": rejectHoldRemoval, "the flags cannot be reset": rejectSuspectResets} {
		t.Run(name, func(t *testing.T) {
			e, path := tripwireHoldEngine(t)
			flaggedCapture(t, e)
			rejectWrites(t, path, failure)
			key := RetentionHoldKey(holdNode, heldTarget)

			if _, err := e.Store.ClearTargetHold(holdNode, heldTarget, key); err == nil {
				t.Fatal("a clear that could not finish must say so")
			}

			noted, _ := e.Store.GetSetting(key, "")
			flagged, _ := e.Store.TargetSuspect(holdNode, heldTarget)
			if noted == "" || flagged != holdReason {
				t.Errorf("a failed clear must leave both records as they were: note %q, flag %q", noted, flagged)
			}
			e.PruneAll(context.Background())
			if got := backupsOf(t, e, heldTarget); got != 4 {
				t.Errorf("pruning resumed after a failed clear: %d backups left", got)
			}
		})
	}
}

func TestClearingAHoldResumesPruning(t *testing.T) {
	e, _ := tripwireHoldEngine(t)
	flaggedCapture(t, e)

	reset, err := e.Store.ClearTargetHold(holdNode, heldTarget, RetentionHoldKey(holdNode, heldTarget))

	if err != nil || reset != 1 {
		t.Fatalf("the one flagged backup must be reset: %d %v", reset, err)
	}
	if reason, err := e.RetentionHoldReason(holdNode, heldTarget); err != nil || reason != "" {
		t.Errorf("no hold may remain: %q %v", reason, err)
	}
	e.PruneAll(context.Background())
	if got := backupsOf(t, e, heldTarget); got != 1 {
		t.Errorf("pruning must resume once the hold is cleared: %d backups left, want 1", got)
	}
}

func TestAHoldThatCannotBeReadIsAHold(t *testing.T) {
	e, _ := tripwireHoldEngine(t)
	e.Store.Close()

	if !e.retentionHeld(holdNode, heldTarget) {
		t.Error("a hold state that cannot be read must hold retention")
	}
}
