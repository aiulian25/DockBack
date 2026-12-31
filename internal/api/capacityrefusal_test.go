package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dockback/internal/backup"
	"dockback/internal/dockercli"
)

// FIX-032. The capacity verdict the plan shows is the one the restore is held
// to: the same sum, for the same selection, in the same folder.

const (
	capacityFolder  = "/srv/data"
	gibibyte        = int64(1) << 30
	payloadOfMember = 6 * gibibyte
)

// capacityServer has one stack member whose restore writes payloadOfMember into
// capacityFolder on node n1, which has that much free space.
func capacityServer(t *testing.T, freeBytes int64) (*Server, []backup.StackPlanEntry) {
	t.Helper()
	s := stackKeyServer(t)
	mkStackMember(t, s, "member", "n1", "blog", "app", "blog-app")
	row, err := s.store.GetBackup("member")
	if err != nil {
		t.Fatal(err)
	}
	var man backup.Manifest
	if err := json.Unmarshal([]byte(row.ManifestJSON), &man); err != nil {
		t.Fatal(err)
	}
	man.SelectionBytes = payloadOfMember
	manifest, _ := json.Marshal(man)
	row.ManifestJSON = string(manifest)
	if err := s.store.UpdateBackup(row); err != nil {
		t.Fatal(err)
	}
	s.fsUsage = newFSUsageCache()
	if freeBytes > 0 {
		s.fsUsage.entries["n1\x00"+capacityFolder] = fsUsageEntry{usage: dockercli.FSUsage{Filesystem: "disk", FreeBytes: freeBytes, TotalBytes: 100 * gibibyte}, at: time.Now()}
	}
	if freeBytes == 0 {
		s.fsUsage.entries["n1\x00"+capacityFolder] = fsUsageEntry{err: context.DeadlineExceeded, at: time.Now()}
	}
	plan, _, err := s.engine.PlanStack("n1", "blog", "")
	if err != nil {
		t.Fatal(err)
	}
	return s, plan
}

func TestARestoreThatDoesNotFitIsRefusedByTheServer(t *testing.T) {
	s, plan := capacityServer(t, 3*gibibyte)

	refusal := s.capacityRefusal(context.Background(), "n1", plan, false, capacityFolder, "", "")

	if refusal == nil || !refusal.Refuse || refusal.PayloadBytes != payloadOfMember || refusal.FreeBytes != 3*gibibyte {
		t.Fatalf("6 GiB into 3 GiB free must be refused with those numbers: %+v", refusal)
	}
	message := capacityRefusalMessage(refusal)
	if !strings.Contains(message, "not enough room") || !strings.Contains(message, capacityFolder) {
		t.Errorf("the refusal must say what and where: %s", message)
	}
}

func TestOnlyARefusalStopsTheRestore(t *testing.T) {
	cases := map[string]struct {
		freeBytes int64
		filesOnly bool
		selected  bool
	}{
		"plenty of room":                          {freeBytes: 90 * gibibyte, selected: true},
		"a tight fit that clears the margin":      {freeBytes: 20 * gibibyte, selected: true},
		"the free space could not be read":        {freeBytes: 0, selected: true},
		"files only, which writes no payload":     {freeBytes: 3 * gibibyte, filesOnly: true, selected: true},
		"the service was left out of the restore": {freeBytes: 3 * gibibyte, selected: false},
	}
	for name, tc := range cases {
		s, plan := capacityServer(t, tc.freeBytes)
		selected := plan
		if !tc.selected {
			selected = nil
		}
		if refusal := s.capacityRefusal(context.Background(), "n1", selected, tc.filesOnly, capacityFolder, "", ""); refusal != nil {
			t.Errorf("%s: the restore must not be stopped: %+v", name, refusal)
		}
	}
}

// The plan and the restore reach the same verdict for the same request, and a
// plan for a files-only restore carries no payload verdict to be blocked by.
func TestThePlanShowsTheVerdictTheRestoreEnforces(t *testing.T) {
	s, plan := capacityServer(t, 3*gibibyte)
	planned := func(query string) *backup.RestoreCapacity {
		request := httptest.NewRequest(http.MethodGet, "/plan?host_base_dir="+capacityFolder+query, nil)
		request.SetPathValue("id", "n1")
		request.SetPathValue("project", "blog")
		rec := httptest.NewRecorder()
		s.handleStackRestorePlan(rec, request)
		if rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		var got struct {
			Capacity *backup.RestoreCapacity `json:"capacity"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got.Capacity
	}

	shown := planned("")
	enforced := s.capacityRefusal(context.Background(), "n1", plan, false, capacityFolder, "", "")
	if shown == nil || enforced == nil || shown.Refuse != enforced.Refuse || shown.AfterBytes != enforced.AfterBytes {
		t.Fatalf("plan %+v and restore %+v must agree", shown, enforced)
	}
	if filesOnly := planned("&files_only=true"); filesOnly != nil {
		t.Errorf("a files-only plan must carry no payload verdict: %+v", filesOnly)
	}
}
