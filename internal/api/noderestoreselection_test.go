package api

import (
	"context"
	"strings"
	"testing"

	"dockback/internal/backup"
	"dockback/internal/store"
)

// FIX-011. A whole-node restore that the operator narrowed to some members of a
// compose project restores those members only, from the backups its plan showed.
// The members here are write-only with no key supplied, so each restore stops at
// its first check, before any write, naming the member it was about to restore.

const selectionProject = "project"

func selectionServer(t *testing.T) *Server {
	t.Helper()
	s := newTestServer(t)
	s.engine = &backup.Engine{Store: s.store, Log: func(string, string, string) {}}
	for _, name := range []string{"alpha", "zulu"} {
		b := &store.Backup{ID: name, Stack: selectionProject, TargetName: name, NodeID: "n", Status: "success", Verified: "verified", ManifestJSON: `{"wrapped_key_pub":"fixture"}`}
		if err := s.store.CreateBackup(b); err != nil {
			t.Fatal(err)
		}
		if err := s.store.UpdateBackup(b); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func selectedUnit(services ...string) nodeRestoreUnit {
	plan := make([]runbookService, 0, len(services))
	for _, name := range services {
		plan = append(plan, runbookService{Container: selectionProject + "-" + name + "-1", Service: name, Stack: selectionProject, backupID: name})
	}
	return nodeRestoreUnits(plan)[0]
}

func TestANodeRestoreChecksOnlyTheMembersItWasGiven(t *testing.T) {
	s := selectionServer(t)
	for _, target := range []string{"n", "other"} {
		err := s.restoreNodeStackUnit(context.Background(), nodeRestoreRun{SourceID: "n", TargetID: target}, selectedUnit("zulu"))
		if err == nil || !strings.Contains(err.Error(), "zulu") || strings.Contains(err.Error(), "alpha") {
			t.Errorf("restoring to %q: only zulu was selected, but the restore reached: %v", target, err)
		}
	}
}

func TestANodeRestoreOfEveryMemberStillCoversTheWholeProject(t *testing.T) {
	s := selectionServer(t)
	err := s.restoreNodeStackUnit(context.Background(), nodeRestoreRun{SourceID: "n", TargetID: "n"}, selectedUnit("alpha", "zulu"))
	if err == nil || !strings.Contains(err.Error(), "alpha") {
		t.Errorf("with both members selected the restore must reach alpha, got: %v", err)
	}
}

func TestANodeRestoreRefusesAPlanTheCatalogNoLongerMatches(t *testing.T) {
	s := selectionServer(t)
	unit := selectedUnit("zulu")
	if err := s.store.DeleteBackup("zulu"); err != nil {
		t.Fatal(err)
	}
	err := s.restoreNodeStackUnit(context.Background(), nodeRestoreRun{SourceID: "n", TargetID: "n"}, unit)
	if err == nil || !strings.Contains(err.Error(), "plan has changed") || strings.Contains(err.Error(), "alpha") {
		t.Errorf("a selected backup that is gone must refuse the restore and not fall back to a sibling, got: %v", err)
	}

	unrecorded := selectedUnit("alpha")
	unrecorded.Services[0].backupID = ""
	err = s.restoreNodeStackUnit(context.Background(), nodeRestoreRun{SourceID: "n", TargetID: "n"}, unrecorded)
	if err == nil || !strings.Contains(err.Error(), "no restorable backup") {
		t.Errorf("a member with no backup recorded must be refused, got: %v", err)
	}
}
