package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dockback/internal/store"
)

// FIX-087. Previewing a policy that has not been saved writes nothing, and a
// prune runs only on the saved policy its preview showed.

const savedGenerations = "5"

type draftPreview struct {
	TotalPrune int             `json:"total_prune"`
	Policy     retentionCounts `json:"policy"`
	Targets    []struct {
		Target string `json:"target"`
		Prune  int    `json:"prune"`
	} `json:"targets"`
}

func draftServer(t *testing.T) *Server {
	t.Helper()
	s := previewServer(t)
	if err := s.store.SetSetting(retentionGenerationsKey, savedGenerations); err != nil {
		t.Fatal(err)
	}
	for age, id := range []string{"newest", "middle", "oldest"} {
		mkRetentionRow(t, s, id, "verified", "", age+1)
	}
	return s
}

func previewDraft(t *testing.T, s *Server, body string) (*httptest.ResponseRecorder, draftPreview) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handleRetentionPreviewDraft(rec, httptest.NewRequest(http.MethodPost, "/api/retention/preview", strings.NewReader(body)))
	var out draftPreview
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func settingsSnapshot(t *testing.T, s *Server) string {
	t.Helper()
	keys := []string{retentionGenerationsKey, retentionDailyKey, retentionWeeklyKey, retentionMonthlyKey, retentionYearlyKey,
		retentionAutopruneKey, retentionPruneScheduleKey, retentionPruneLastRunKey, scheduleKey, policyDestinationsKey}
	var parts []string
	for _, key := range keys {
		value, _ := s.store.GetSetting(key, "<unset>")
		parts = append(parts, key+"="+value)
	}
	return strings.Join(parts, "\n")
}

func prune(s *Server, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.handleRetentionPrune(rec, httptest.NewRequest(http.MethodPost, "/api/retention/prune", strings.NewReader(body)))
	return rec
}

func TestPreviewingADraftPolicyShowsItsEffectAndSavesNothing(t *testing.T) {
	s := draftServer(t)
	before := settingsSnapshot(t, s)

	rec, preview := previewDraft(t, s, `{"generations":1}`)

	if rec.Code != http.StatusOK || preview.TotalPrune != 2 || preview.Policy.Generations != 1 {
		t.Fatalf("the draft keeps one of three, so two must show as pruned: %d %s", rec.Code, rec.Body)
	}
	if after := settingsSnapshot(t, s); after != before {
		t.Errorf("a preview must not write the policy:\nbefore\n%s\nafter\n%s", before, after)
	}
	saved := retentionPreview(t, s)
	for id, item := range saved {
		if item.Action != "keep" {
			t.Errorf("under the saved policy %s is kept, but the saved preview says %q", id, item.Action)
		}
	}
	s.engine.PruneAll(t.Context())
	for _, id := range []string{"newest", "middle", "oldest"} {
		if _, err := s.store.GetBackup(id); err != nil {
			t.Errorf("a sweep after the preview deleted %s under a policy nobody saved: %v", id, err)
		}
	}
}

func TestADraftPreviewKeepsAContainersOwnOverride(t *testing.T) {
	s := draftServer(t)
	if err := s.store.SetPolicyOverride(store.ContainerScope("n1", "app"), store.PolicyOverride{OverrideRetention: true, Generations: 3}); err != nil {
		t.Fatal(err)
	}

	_, preview := previewDraft(t, s, `{"generations":1}`)

	if preview.TotalPrune != 0 {
		t.Errorf("the container keeps three by its own override, whatever the draft global says: %+v", preview)
	}
}

func TestAPruneRunsOnlyOnThePolicyItsPreviewShowed(t *testing.T) {
	s := draftServer(t)
	_, draft := previewDraft(t, s, `{"generations":1}`)
	previewed, _ := json.Marshal(map[string]any{"previewed": draft.Policy})

	if rec := prune(s, string(previewed)); rec.Code != http.StatusConflict {
		t.Fatalf("a prune naming a policy that was never saved must be refused: %d %s", rec.Code, rec.Body)
	}
	for _, id := range []string{"newest", "middle", "oldest"} {
		if _, err := s.store.GetBackup(id); err != nil {
			t.Fatalf("a refused prune deleted %s: %v", id, err)
		}
	}

	if err := s.store.SetSetting(retentionGenerationsKey, "1"); err != nil {
		t.Fatal(err)
	}
	if rec := prune(s, string(previewed)); rec.Code != http.StatusOK {
		t.Fatalf("once that policy is the saved one the prune runs: %d %s", rec.Code, rec.Body)
	}
	if rec := prune(s, ""); rec.Code != http.StatusOK {
		t.Errorf("a caller that names no preview is served as before: %d %s", rec.Code, rec.Body)
	}
	if rec := prune(s, "{}"); rec.Code != http.StatusOK {
		t.Errorf("an empty request is served as before: %d %s", rec.Code, rec.Body)
	}
}
