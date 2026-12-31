package api

import (
	"database/sql"
	"net/http"
	"path/filepath"
	"testing"

	"dockback/internal/backup"
	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// FIX-107: clearing a hold answers "cleared" only when it was. A clear the
// catalog refused leaves the hold, says so, and writes no audit entry.

const tripwireClearAction = "tripwire.clear"

func clearAudits(t *testing.T, s *Server) int {
	t.Helper()
	entries, err := s.store.ListAudit(100)
	if err != nil {
		t.Fatal(err)
	}
	cleared := 0
	for _, entry := range entries {
		if entry.Action == tripwireClearAction {
			cleared++
		}
	}
	return cleared
}

func TestClearingAHoldReportsAFailedWrite(t *testing.T) {
	catalog := filepath.Join(t.TempDir(), "hold.db")
	s := stepUpRestoreServerAt(t, catalog)
	s.stats = map[string]*nodeStat{gateNode: {Containers: []*dockercli.Container{{ID: gateContainer, Name: gateContainer}}}}
	flagged := &store.Backup{ID: "flagged", NodeID: gateNode, TargetName: gateContainer, Status: "running"}
	if err := s.store.CreateBackup(flagged); err != nil {
		t.Fatal(err)
	}
	if err := s.store.PublishBackupCapture(flagged.ID, store.BackupCapture{Suspect: "mass-change"}); err != nil {
		t.Fatal(err)
	}
	hold := backup.RetentionHoldKey(gateNode, gateContainer)
	if err := s.store.SetSetting(hold, "mass-change|1"); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", catalog)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER reject_reset BEFORE UPDATE OF suspect ON backups WHEN NEW.suspect = '' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`); err != nil {
		t.Fatal(err)
	}

	if rec := clearHold(s, withPassword()); rec.Code != http.StatusInternalServerError {
		t.Fatalf("a clear the catalog refused: %d %s, want 500", rec.Code, rec.Body)
	}
	if held, _ := s.store.GetSetting(hold, ""); held == "" || s.tripwireHoldReason(gateNode, gateContainer) == "" {
		t.Error("the hold must still be in place and still shown")
	}
	if got := clearAudits(t, s); got != 0 {
		t.Errorf("a clear that did not happen was audited %d time(s)", got)
	}

	if _, err := raw.Exec(`DROP TRIGGER reject_reset`); err != nil {
		t.Fatal(err)
	}
	if rec := clearHold(s, withPassword()); rec.Code != http.StatusOK {
		t.Fatalf("the retry: %d %s", rec.Code, rec.Body)
	}
	if s.tripwireHoldReason(gateNode, gateContainer) != "" || clearAudits(t, s) != 1 {
		t.Errorf("the retry must clear the hold and be audited once: reason %q, audits %d", s.tripwireHoldReason(gateNode, gateContainer), clearAudits(t, s))
	}
}
