package api

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"dockback/internal/backup"
	"dockback/internal/dockercli"
	"dockback/internal/store"
)

func TestMountReviewAtomicScopedAndStale(t *testing.T) {
	s := newTestServer(t)
	ms := []dockercli.Mount{{Type: "bind", Source: "/srv/shared", Destination: "/data", RW: true}, {Type: "volume", Name: "other", Destination: "/more"}}
	cs := []*dockercli.Container{{ID: "a", Name: "web", Mounts: ms}, {ID: "b", Name: "api", Mounts: ms}, {ID: "hidden", Name: "helper", Mounts: ms, Helper: true}}
	call := func(method string, changes ...reviewChange) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.applyMountReview(w, httptest.NewRequest(method, "/", nil), "node", cs, changes)
		return w
	}
	b := &store.Backup{ID: "first", TargetName: "web", NodeID: "node", CreatedAt: 12, Status: "success", ManifestJSON: `{"volumes":[{"name":"other","destination":"/more"}],"skipped_mounts":[{"destination":"/data","source":"/srv/shared","type":"bind"}],"secret":"do-not-send"}`}
	if err := s.store.CreateBackup(b); err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}
	w := call("GET")
	var entries []reviewContainer
	if err := json.Unmarshal(w.Body.Bytes(), &entries); err != nil || len(entries) != 2 || strings.Contains(w.Body.String(), "do-not-send") || entries[0].Mounts[0].Result != "skipped" || entries[0].Mounts[1].Result != "included" {
		t.Fatal(w.Body.String())
	}
	first := reviewChange{"a", entries[0].Revision, map[string]string{"/data": "include"}}
	second := reviewChange{"b", entries[1].Revision, map[string]string{"/data": "exclude"}}
	key := backup.MountSelectionKey("node", "web")
	checkUnchanged := func() {
		t.Helper()
		if v, _ := s.store.GetSetting(key, ""); v != "" {
			t.Fatal(v)
		}
	}
	checkUnchanged()
	cs[1].ID = "replaced"
	if w := call("PUT", first, second); w.Code != 409 {
		t.Fatal(w.Code)
	}
	checkUnchanged()
	cs[1].ID = "b"
	cs[1].Labels = map[string]string{"dockback.mounts.exclude": "/data"}
	if w := call("PUT", first, second); w.Code != 403 {
		t.Fatal(w.Code)
	}
	checkUnchanged()
	cs[1].Labels = nil
	cs[1].Mounts = []dockercli.Mount{ms[1], ms[0]}
	cs[1].Mounts[1].Source = "/srv/different"
	if w := call("PUT", first, second); w.Code != 409 {
		t.Fatal(w.Code)
	}
	checkUnchanged()
	cs[1].Mounts[1] = ms[0]
	if w := call("PUT", first, first); w.Code != 400 {
		t.Fatal(w.Code)
	}
	if w := call("PUT", first, second); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := call("PUT", first); w.Code != 409 {
		t.Fatal(w.Code)
	}
	if v, _ := s.store.GetSetting(backup.MountSelectionKey("another", "web"), ""); v != "" {
		t.Fatal(v)
	}
	if err := s.store.SetSettingsIf(map[string]string{key: ""}, map[string]string{key: "stale", "other": "bad"}); !errors.Is(err, store.ErrSettingsChanged) {
		t.Fatal(err)
	}
	if v, _ := s.store.GetSetting("other", ""); v != "" {
		t.Fatal(v)
	}
	if v, _ := s.store.GetSetting(key, ""); !strings.Contains(v, `"selected":["/data"]`) {
		t.Fatal(v)
	}
}
