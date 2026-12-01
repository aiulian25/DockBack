package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"dockback/internal/backup"
	"dockback/internal/store"
)

// ADV-07: the password gate was tested as a function and never where it is called,
// so deleting a call left every test green. These run the handlers themselves, with
// the container resolved from a stub in place of a Docker daemon.

const gateImage = "postgres:16" // a database image, so it may be marked critical

func gatedServer(t *testing.T) *Server {
	t.Helper()
	s := stepUpRestoreServer(t)
	s.containerLookup = func(context.Context, string, string) (containerIdentity, error) {
		return containerIdentity{Name: gateContainer, Image: gateImage}, nil
	}
	return s
}

// callContainerRoute runs one per-container handler as a signed-in request.
func callContainerRoute(handler http.HandlerFunc, method string, body any) *httptest.ResponseRecorder {
	r := signedIn(method, "/api/nodes/"+gateNode+"/containers/"+gateContainer, body)
	r.SetPathValue("id", gateNode)
	r.SetPathValue("cid", gateContainer)
	rec := httptest.NewRecorder()
	handler(rec, r)
	return rec
}

func withConfirmation(body map[string]any) map[string]any {
	confirmed := map[string]any{"password": rsPassword}
	for key, value := range body {
		confirmed[key] = value
	}
	return confirmed
}

func TestSavingHooksThroughTheHandlerNeedsThePassword(t *testing.T) {
	s := gatedServer(t)
	key := backup.HooksSettingKey(gateNode, gateContainer)
	hooks := map[string]any{"pre": []string{"id > /data/proof"}, "user": "0"}

	if rec := callContainerRoute(s.handleSetContainerHooks, "PUT", hooks); rec.Code != http.StatusUnauthorized {
		t.Fatalf("hooks on the session alone: %d %s, want 401", rec.Code, rec.Body.String())
	}
	if saved, _ := s.store.GetSetting(key, ""); saved != "" {
		t.Fatalf("a refused save must store nothing, got %s", saved)
	}
	if rec := callContainerRoute(s.handleSetContainerHooks, "PUT", map[string]any{"pre": []string{}, "post": []string{}}); rec.Code != http.StatusOK {
		t.Fatalf("an empty hook form must save with no prompt: %d %s", rec.Code, rec.Body.String())
	}
	if rec := callContainerRoute(s.handleSetContainerHooks, "PUT", withConfirmation(hooks)); rec.Code != http.StatusOK {
		t.Fatalf("hooks with the password: %d %s", rec.Code, rec.Body.String())
	}
	if saved, _ := s.store.GetSetting(key, ""); saved == "" {
		t.Fatal("a confirmed save must be stored")
	}
}

func TestSavingAnExportProfileThroughEitherHandlerNeedsThePassword(t *testing.T) {
	profile := map[string]any{"dir": "/data/export", "export_cmd": "id > /data/proof", "import_cmd": "true", "user": "0"}
	routes := map[string]struct {
		method  string
		handler func(*Server) http.HandlerFunc
	}{
		"save":   {"PUT", func(s *Server) http.HandlerFunc { return s.handleSetExportProfile }},
		"import": {"POST", func(s *Server) http.HandlerFunc { return s.handleExportProfileImport }},
	}
	for name, route := range routes {
		t.Run(name, func(t *testing.T) {
			s := gatedServer(t)
			key := backup.ExportProfileKey(gateNode, gateContainer)
			if rec := callContainerRoute(route.handler(s), route.method, profile); rec.Code != http.StatusUnauthorized {
				t.Fatalf("on the session alone: %d %s, want 401", rec.Code, rec.Body.String())
			}
			if saved, _ := s.store.GetSetting(key, ""); saved != "" {
				t.Fatalf("a refused save must store nothing, got %s", saved)
			}
			if rec := callContainerRoute(route.handler(s), route.method, withConfirmation(profile)); rec.Code != http.StatusOK {
				t.Fatalf("with the password: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestTakingRestoreProtectionOffThroughEachHandlerNeedsThePassword(t *testing.T) {
	t.Run("the restore-protection switch", func(t *testing.T) {
		s := gatedServer(t)
		if rec := callContainerRoute(s.handleSetRestoreStepUp, "PUT", map[string]any{"require": true}); rec.Code != http.StatusOK {
			t.Fatalf("turning protection on must be free: %d %s", rec.Code, rec.Body.String())
		}
		if rec := callContainerRoute(s.handleSetRestoreStepUp, "PUT", map[string]any{"require": false}); rec.Code != http.StatusUnauthorized {
			t.Fatalf("turning it off on the session alone: %d, want 401", rec.Code)
		}
		if !s.restoreStepUpRequired(gateNode, gateContainer) {
			t.Fatal("a refused change must leave the container protected")
		}
		if rec := callContainerRoute(s.handleSetRestoreStepUp, "PUT", withConfirmation(map[string]any{"require": false})); rec.Code != http.StatusOK {
			t.Fatalf("turning it off with the password: %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("unmarking a critical database", func(t *testing.T) {
		s := gatedServer(t)
		markCritical(t, s, gateNode, gateContainer)
		unmark := map[string]any{"enabled": false, "rpo_seconds": 0}
		if rec := callContainerRoute(s.handleSetCritical, "PUT", unmark); rec.Code != http.StatusUnauthorized {
			t.Fatalf("unmarking on the session alone: %d %s, want 401", rec.Code, rec.Body.String())
		}
		if !s.isCriticalDB(gateNode, gateContainer) {
			t.Fatal("a refused change must leave the mark in place")
		}
		if rec := callContainerRoute(s.handleSetCritical, "PUT", withConfirmation(unmark)); rec.Code != http.StatusOK {
			t.Fatalf("unmarking with the password: %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("dropping write-only required", func(t *testing.T) {
		s := gatedServer(t)
		if err := s.engine.SetRequireWriteOnly(gateNode, gateContainer, true); err != nil {
			t.Fatal(err)
		}
		drop := map[string]any{"require": false}
		if rec := callContainerRoute(s.handleSetRequireWriteOnly, "PUT", drop); rec.Code != http.StatusUnauthorized {
			t.Fatalf("dropping it on the session alone: %d %s, want 401", rec.Code, rec.Body.String())
		}
		if !s.engine.RequireWriteOnly(gateNode, gateContainer) {
			t.Fatal("a refused change must leave the requirement in place")
		}
		if rec := callContainerRoute(s.handleSetRequireWriteOnly, "PUT", withConfirmation(drop)); rec.Code != http.StatusOK {
			t.Fatalf("dropping it with the password: %d %s", rec.Code, rec.Body.String())
		}
	})
}

// A backup that is being deleted is not a recovery point: a restore of it is refused.
func TestRestoringABackupThatIsBeingDeletedIsRefused(t *testing.T) {
	s := stepUpRestoreServer(t)
	mkRestorable(t, s, "going", gateNode, gateContainer)
	row, err := s.store.GetBackup("going")
	if err != nil {
		t.Fatal(err)
	}
	row.Status = store.BackupStatusDeleting
	if err := s.store.UpdateBackup(row); err != nil {
		t.Fatal(err)
	}
	rec := postRestore(s, "going", map[string]any{"node_id": gateNode, "target_id": "c1", "volumes": true, "confirm": true})
	if rec.Code != http.StatusConflict {
		t.Fatalf("restore of a backup being deleted: %d %s, want 409", rec.Code, rec.Body.String())
	}
}

// A backup that is being deleted was not a run that succeeded or failed.
func TestABackupBeingDeletedIsLeftOutOfTheSuccessRate(t *testing.T) {
	rows := []*store.Backup{
		{Status: "success", Verified: "verified", CreatedAt: 100},
		{Status: store.BackupStatusDeleting, Verified: "verified", CreatedAt: 100},
	}
	total, verified, failed := aggregateBackupCounts(rows, 1)
	if total != 1 || verified != 1 || failed != 0 {
		t.Fatalf("total=%d verified=%d failed=%d, want only the successful backup counted", total, verified, failed)
	}
}
