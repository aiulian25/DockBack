package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPortainerRestoreRequiresOptInAndFreshAuth(t *testing.T) {
	s := stepUpRestoreServer(t)
	mkStackMember(t, s, "b-web", "local", "app", "web", "app-web")
	for _, tc := range []struct {
		setting, query, body string
		want                 int
	}{
		{"", "", `{"portainer_token":"test"}`, http.StatusBadRequest},
		{"auto", "", `{"portainer_token":""}`, http.StatusBadRequest},
		{"auto", "?service=web", `{"portainer_token":"test"}`, http.StatusBadRequest},
		{"auto", "", `{"portainer_token":"test"}`, http.StatusUnauthorized},
	} {
		t.Setenv("DOCKBACK_PORTAINER_CONTAINER", tc.setting)
		r := httptest.NewRequest("POST", "/api/nodes/local/stacks/app/restore"+tc.query, strings.NewReader(tc.body))
		r.SetPathValue("id", "local")
		r.SetPathValue("project", "app")
		rec := httptest.NewRecorder()
		s.handleRestoreStack(rec, r)
		if rec.Code != tc.want {
			t.Errorf("setting %q query %q got %d, want %d: %s", tc.setting, tc.query, rec.Code, tc.want, rec.Body.String())
		}
	}
}

func TestPortainerExportTicketScope(t *testing.T) {
	seen := map[string]bool{}
	for _, q := range []string{"", "?portainer=1", "?portainer=1&group=a", "?portainer=1&group=b"} {
		r := httptest.NewRequest("GET", "/download"+q, nil)
		purpose, group := stackDownloadScope(r)
		if seen[purpose] || group != r.URL.Query().Get("group") {
			t.Fatalf("incorrect ticket scope for %q", q)
		}
		seen[purpose] = true
	}
}
