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
		s.applyMountReview(w, httptest.NewRequest(method, "/", nil), "node", cs, changes, nil)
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

func TestMountFolderReviewAtomicAndServerScoped(t *testing.T) {
	s := newTestServer(t)
	s.engine = &backup.Engine{Store: s.store}
	ms := []dockercli.Mount{{Type: "bind", Source: "/srv/apps/shared", Destination: "/dir", RW: true}, {Type: "volume", Name: "app", Source: "/only/volume", Destination: "/vol"}}
	cs := []*dockercli.Container{{ID: "a", Name: "web", Mounts: ms}, {ID: "b", Name: "worker", Mounts: ms}}
	call := func(method string, folders *folderEdit, changes ...reviewChange) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.applyMountReview(w, httptest.NewRequest(method, "/?folders=1", nil), "server", cs, changes, folders)
		return w
	}
	read := func() mountSnapshot {
		t.Helper()
		w := call("GET", nil)
		var snap mountSnapshot
		if err := json.Unmarshal(w.Body.Bytes(), &snap); err != nil || len(snap.Containers) != 2 || strings.Join(snap.Suggestions, ",") != "/srv,/srv/apps" {
			t.Fatal(w.Body.String())
		}
		return snap
	}
	before := read()
	edit := &folderEdit{Paths: []string{"/srv/apps"}, Revision: before.Revision}
	exception := reviewChange{"b", before.Containers[1].Revision, map[string]string{"/dir": "exclude"}}
	for _, p := range []string{"/", "/srv/../bad", "/unlisted", "/only"} {
		if w := call("PUT", &folderEdit{Paths: []string{p}, Revision: before.Revision}, exception); w.Code != 400 {
			t.Fatal(p, w.Code)
		}
	}
	cs[0].ID = "replacement"
	if w := call("PUT", edit, exception); w.Code != 409 {
		t.Fatal(w.Code)
	}
	cs[0].ID = "a"
	if read().Revision != before.Revision {
		t.Fatal("rejected save changed state")
	}
	if w := call("PUT", edit, exception); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if w := call("PUT", edit); w.Code != 409 {
		t.Fatal("stale folder write", w.Code)
	}
	// A change to folders also invalidates individual choices made against
	// the old preview, even when this container itself has not changed.
	stale := reviewChange{"a", before.Containers[0].Revision, map[string]string{"/dir": "auto"}}
	if w := call("PUT", nil, stale); w.Code != 409 {
		t.Fatal("stale individual choice was accepted", w.Code)
	}
	after := read()
	if strings.Join(after.Folders, ",") != "/srv/apps" {
		t.Fatal(after.Folders)
	}
	for i, c := range cs {
		sel, _ := s.engine.InventorySelection("server", c)
		if (len(sel) == 1) != (i == 0) {
			t.Fatal(c.Name, sel)
		}
	}
	if w := call("PUT", &folderEdit{Paths: []string{}, Revision: after.Revision}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if len(read().Folders) != 0 {
		t.Fatal("failed removal")
	}
	if sel, ok := s.engine.InventorySelection("server", cs[1]); !ok || len(sel) != 0 {
		t.Fatal("lost individual exclusion")
	}
}

func TestMountFolderSharedBindDedup(t *testing.T) {
	s := newTestServer(t)
	s.engine = &backup.Engine{Store: s.store}
	if err := s.store.SetSetting(backup.MountFoldersKey("server"), `["/srv/apps"]`); err != nil {
		t.Fatal(err)
	}
	ms := []dockercli.Mount{{Type: "bind", Source: "/srv/apps/shared", Destination: "/dir", RW: true}}
	cs := []*dockercli.Container{{ID: "a", Name: "web", Mounts: ms}, {ID: "b", Name: "worker", Mounts: ms}}
	selections, owners, _ := s.sharedBindDedup("server", cs)
	if !owners["web"] || selections["worker"] == nil || len(selections["worker"]) != 0 {
		t.Fatal(owners, selections)
	}
}

func TestMountReviewReflectsLiveLabelBeforeReconciliation(t *testing.T) {
	c := &dockercli.Container{ID: "c", Name: "web", Labels: map[string]string{"dockback.mounts.exclude": "/private"}, Mounts: []dockercli.Mount{
		{Type: "bind", Source: "/srv/private", Destination: "/private", RW: true},
		{Type: "bind", Source: "/srv/public", Destination: "/public", RW: true},
	}}
	row, err := reviewInventory("node", c, `["/private"]`, `["/srv"]`)
	if err != nil || !row.Locked || len(row.Mounts) != 2 || row.Mounts[0].Choice != "exclude" || row.Mounts[1].Choice != "include" || row.Mounts[0].Remembered {
		t.Fatal(row, err)
	}
}
