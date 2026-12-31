package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dockback/internal/backup"
	"dockback/internal/store"
)

// FIX-010: a pin is only acknowledged when the catalog took it. A backup that
// does not exist, or whose deletion has already started, is told so.
func TestPinningIsOnlyAcknowledgedWhenItWasSaved(t *testing.T) {
	s := newTestServer(t)
	s.engine = &backup.Engine{Store: s.store, Log: func(string, string, string) {}}
	for id, status := range map[string]string{"whole": "success", "leaving": store.BackupStatusDeleting} {
		b := &store.Backup{ID: id, NodeID: "n", TargetName: "web", Status: status}
		if err := s.store.CreateBackup(b); err != nil {
			t.Fatal(err)
		}
		if err := s.store.UpdateBackup(b); err != nil {
			t.Fatal(err)
		}
	}
	pin := func(id string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/api/backups/"+id+"/pin", strings.NewReader(`{"pinned":true}`))
		req.SetPathValue("id", id)
		rec := httptest.NewRecorder()
		s.handleSetBackupPin(rec, req)
		return rec
	}

	if rec := pin("whole"); rec.Code != http.StatusOK {
		t.Fatalf("pinning a finished backup: %d %s", rec.Code, rec.Body)
	}
	if row, err := s.store.GetBackup("whole"); err != nil || !row.Pinned {
		t.Fatalf("the acknowledged pin must be in the catalog: %+v %v", row, err)
	}
	if rec := pin("leaving"); rec.Code != http.StatusConflict {
		t.Errorf("pinning a backup whose deletion has started: %d %s, want a conflict", rec.Code, rec.Body)
	}
	if row, _ := s.store.GetBackup("leaving"); row == nil || row.Pinned {
		t.Errorf("a refused pin must not be stored: %+v", row)
	}
	if rec := pin("missing"); rec.Code != http.StatusNotFound {
		t.Errorf("pinning a backup that does not exist: %d, want not found", rec.Code)
	}
}
