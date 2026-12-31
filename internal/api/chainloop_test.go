package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dockback/internal/store"
)

// A backup whose recorded parents lead back into themselves: its detail page
// must still load and say so, and a delete must be refused, not hang.

func loopingBackups(t *testing.T, s *Server) {
	t.Helper()
	for id, parent := range map[string]string{"loop-a": "loop-b", "loop-b": "loop-a"} {
		manifest, _ := json.Marshal(map[string]any{"backup_id": id, "incremental": true, "parent": parent})
		row := &store.Backup{ID: id, NodeID: "n1", TargetName: "app", Status: "success", Verified: "ok", CreatedAt: 1_700_000_000, ManifestJSON: string(manifest), StorageKey: "k/" + id}
		if err := s.store.CreateBackup(row); err != nil {
			t.Fatal(err)
		}
		if err := s.store.UpdateBackup(row); err != nil {
			t.Fatal(err)
		}
	}
}

func answeredWithin(t *testing.T, handle func(http.ResponseWriter, *http.Request), request *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		handle(rec, request)
		close(done)
	}()
	select {
	case <-done:
		return rec
	case <-time.After(10 * time.Second):
		t.Fatal("the request did not come back")
		return nil
	}
}

func TestABackupInALoopingChainStillShowsItsDetailsAndSaysSo(t *testing.T) {
	s := nodeBackupServer(t)
	loopingBackups(t, s)
	request := httptest.NewRequest(http.MethodGet, "/api/backups/loop-a", nil)
	request.SetPathValue("id", "loop-a")

	rec := answeredWithin(t, s.handleGetBackup, request)

	if rec.Code != http.StatusOK {
		t.Fatalf("details: %d %s", rec.Code, rec.Body.String())
	}
	var shown struct {
		ChainIssue string `json:"chain_issue"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &shown); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(shown.ChainIssue, "leads back into itself") {
		t.Fatalf("the details do not flag the chain: %q", shown.ChainIssue)
	}
}

func TestDeletingABackupInALoopingChainIsRefused(t *testing.T) {
	s := nodeBackupServer(t)
	loopingBackups(t, s)
	request := httptest.NewRequest(http.MethodDelete, "/api/backups/loop-a", nil)
	request.SetPathValue("id", "loop-a")

	rec := answeredWithin(t, s.handleDeleteBackup, request)

	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "leads back into itself") {
		t.Fatalf("want a conflict that says why, got %d %s", rec.Code, rec.Body.String())
	}
	for _, id := range []string{"loop-a", "loop-b"} {
		if _, err := s.store.GetBackup(id); err != nil {
			t.Fatalf("%s was removed: %v", id, err)
		}
	}
}
