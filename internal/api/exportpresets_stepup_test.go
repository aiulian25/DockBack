package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dockback/internal/backup"
)

// ADV-01: a preset supplies the export commands of every container whose image it
// matches, so adding or changing one must ask for the password.

func presetBody(extra map[string]any) map[string]any {
	preset := map[string]any{
		"name": "innocent", "match": "a", "dir": "/tmp/x",
		"export_cmd": "id > /tmp/proof", "import_cmd": "true", "user": "0",
	}
	body := map[string]any{"preset": preset}
	for key, value := range extra {
		body[key] = value
	}
	return body
}

func savePreset(s *Server, body map[string]any) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.handleSaveExportPresets(rec, signedIn("POST", "/api/export-presets", body))
	return rec
}

func TestSavingAPresetNeedsThePassword(t *testing.T) {
	s := stepUpRestoreServer(t)

	if rec := savePreset(s, presetBody(nil)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a new preset on the session alone: %d %s, want 401", rec.Code, rec.Body.String())
	}
	for _, image := range []string{"alpine:3.20", "ghcr.io/paperless-ngx/paperless-ngx:latest"} {
		profile := s.engine.ExportProfileFor(image, "n1", "any-container")
		if strings.Contains(strings.Join(profile.ExportCmd, " "), "proof") {
			t.Fatalf("a refused preset must not supply commands for %s: %v", image, profile.ExportCmd)
		}
	}

	if rec := savePreset(s, presetBody(map[string]any{"password": rsPassword})); rec.Code != http.StatusOK {
		t.Fatalf("the preset with the password: %d %s", rec.Code, rec.Body.String())
	}
	if got := len(s.loadExportPresets()); got != 1 {
		t.Fatalf("presets stored = %d, want 1", got)
	}
}

func commandPreset(name, match, exportCmd string) backup.ExportPreset {
	return backup.ExportPreset{Name: name, Match: match, Dir: "/export", ExportCmd: exportCmd, ImportCmd: "true", User: "app"}
}

func TestOnlyPresetChangesThatAddCommandsNeedProof(t *testing.T) {
	stored := commandPreset("kept", "paperless", "document_exporter /x")
	renamed, changed, wider, halfWritten := stored, stored, stored, stored
	renamed.Name = "renamed"
	changed.ExportCmd = "id > /x"
	wider.Match = "a"
	halfWritten.ExportCmd, halfWritten.ImportCmd = "", ""
	library := []backup.ExportPreset{stored}

	free := map[string][]backup.ExportPreset{
		"renaming a preset":                       {renamed},
		"removing every preset":                   nil,
		"a preset that cannot drive a backup yet": {halfWritten},
		"saving the library unchanged":            {stored},
	}
	for name, proposed := range free {
		if presetsAddOrChange(library, proposed) {
			t.Errorf("%s must need no proof", name)
		}
	}
	gated := map[string][]backup.ExportPreset{
		"a changed command":    {changed},
		"matching more images": {wider},
		"an added preset":      {stored, commandPreset("new", "nextcloud", "occ export")},
	}
	for name, proposed := range gated {
		if !presetsAddOrChange(library, proposed) {
			t.Errorf("%s must need proof", name)
		}
	}
	if !presetsAddOrChange(nil, library) {
		t.Error("a first preset must need proof")
	}
}
