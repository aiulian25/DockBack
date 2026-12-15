package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"dockback/internal/backup"
	"dockback/internal/dockercli"
	"dockback/internal/store"
)

func cleanupServer(t *testing.T) *Server {
	t.Helper()
	st := testStore(t)
	return &Server{store: st, engine: &backup.Engine{Store: st, Reg: dockercli.NewRegistry(), Log: func(string, string, string) {}}}
}

func leftPaused(id string) store.WorkloadHold {
	return store.WorkloadHold{ID: id, NodeID: "node-gone", ContainerID: "c1", OpID: "op", Name: "app", Kind: "pause", State: "acquired"}
}

func cleanupRequest(method, id string) *http.Request {
	r := httptest.NewRequest(method, "/api/unfinished-cleanup/"+id, nil)
	r.SetPathValue("id", id)
	return r
}

func TestUnfinishedCleanupIsListedWithWhatWasFound(t *testing.T) {
	s := cleanupServer(t)
	if err := s.store.AddWorkloadHold(leftPaused("op:c1")); err != nil {
		t.Fatal(err)
	}
	if err := s.store.RecordWorkloadHoldAttempt("op:c1", "its node did not answer", 0, true); err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	s.handleListUnfinishedCleanup(w, httptest.NewRequest(http.MethodGet, "/api/unfinished-cleanup", nil))

	var listed struct {
		Cleanup []struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			Kind          string `json:"kind"`
			Outcome       string `json:"outcome"`
			Attempts      int    `json:"attempts"`
			NeedsOperator bool   `json:"needs_operator"`
		} `json:"cleanup"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil || w.Code != http.StatusOK {
		t.Fatalf("status %d, %v: %s", w.Code, err, w.Body.String())
	}
	if len(listed.Cleanup) != 1 {
		t.Fatalf("listed = %+v", listed.Cleanup)
	}
	row := listed.Cleanup[0]
	if row.ID != "op:c1" || row.Name != "app" || row.Kind != "pause" || row.Outcome != "its node did not answer" || row.Attempts != 1 || !row.NeedsOperator {
		t.Errorf("row = %+v", row)
	}
}

func TestNothingUnfinishedIsAnEmptyListNotNull(t *testing.T) {
	s := cleanupServer(t)

	w := httptest.NewRecorder()
	s.handleListUnfinishedCleanup(w, httptest.NewRequest(http.MethodGet, "/api/unfinished-cleanup", nil))

	if got := strings.TrimSpace(w.Body.String()); got != `{"cleanup":[]}` {
		t.Errorf("body = %s", got)
	}
}

// Asking again on a node that still cannot be reached changes nothing but the count,
// and says so.
func TestRetryingCleanupReportsWhatIsStillLeft(t *testing.T) {
	s := cleanupServer(t)
	if err := s.store.AddWorkloadHold(leftPaused("op:c1")); err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	s.handleRetryCleanup(w, cleanupRequest(http.MethodPost, "op:c1"))

	var answer struct {
		Settled bool               `json:"settled"`
		Cleanup store.WorkloadHold `json:"cleanup"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || w.Code != http.StatusOK {
		t.Fatalf("status %d, %v: %s", w.Code, err, w.Body.String())
	}
	if answer.Settled || answer.Cleanup.Attempts != 1 || !strings.Contains(answer.Cleanup.Outcome, "not connected") {
		t.Errorf("answer = %+v", answer)
	}
	audit, err := s.store.ListAudit(10)
	if err != nil || len(audit) != 1 || audit[0].Action != auditCleanupRetry || audit[0].Target != "app" {
		t.Errorf("audit = %+v, %v", audit, err)
	}
}

func TestDismissingCleanupRemovesItAndIsAudited(t *testing.T) {
	s := cleanupServer(t)
	if err := s.store.AddWorkloadHold(leftPaused("op:c1")); err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	s.handleDismissCleanup(w, cleanupRequest(http.MethodDelete, "op:c1"))

	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if rows, err := s.store.ListWorkloadHolds(); err != nil || len(rows) != 0 {
		t.Errorf("rows = %+v, %v", rows, err)
	}
	audit, err := s.store.ListAudit(10)
	if err != nil || len(audit) != 1 || audit[0].Action != auditCleanupDismiss || audit[0].Target != "app" || !strings.Contains(audit[0].Detail, "pause on node node-gone") {
		t.Errorf("audit = %+v, %v", audit, err)
	}
}

func TestCleanupThatIsGoneIsNotFound(t *testing.T) {
	s := cleanupServer(t)
	for name, handle := range map[string]http.HandlerFunc{"retry": s.handleRetryCleanup, "dismiss": s.handleDismissCleanup} {
		w := httptest.NewRecorder()
		handle(w, cleanupRequest(http.MethodPost, "never-there"))
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d: %s", name, w.Code, w.Body.String())
		}
	}
}

// Both actions change what DockBack will do next, so neither is reachable without a
// session and its CSRF token.
func TestCleanupActionsAreBehindTheSessionAndCSRF(t *testing.T) {
	routes, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{
		`mux.Handle("GET /api/unfinished-cleanup", s.auth(http.HandlerFunc(s.handleListUnfinishedCleanup)))`,
		`mux.Handle("POST /api/unfinished-cleanup/{id}/retry", s.auth(s.csrf(http.HandlerFunc(s.handleRetryCleanup))))`,
		`mux.Handle("DELETE /api/unfinished-cleanup/{id}", s.auth(s.csrf(http.HandlerFunc(s.handleDismissCleanup))))`,
	} {
		if !strings.Contains(string(routes), route) {
			t.Errorf("missing route: %s", route)
		}
	}
	for _, scopes := range []string{"read", "backup", "read,backup,metrics,widget"} {
		if tokenAllows(scopes, http.MethodPost, "/api/unfinished-cleanup/op:c1/retry") || tokenAllows(scopes, http.MethodDelete, "/api/unfinished-cleanup/op:c1") {
			t.Errorf("an API token with %q must not act on unfinished cleanup", scopes)
		}
	}
}
