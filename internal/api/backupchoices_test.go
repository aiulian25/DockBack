package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dockback/internal/backup"
	"dockback/internal/dockercli"
)

// FIX-084. A backup started by a shortcut states no choices. It uses the ones
// remembered for the container and leaves them as they are; only a request that
// states a choice, false and empty included, replaces it.

const choicesNode = "n1"

func choicesServer(t *testing.T) *Server {
	t.Helper()
	s := nodeBackupServer(t)
	seedInventory(t, s, choicesNode, []*dockercli.Container{{ID: "app-id", Name: "app", State: "running"}})
	return s
}

func startBackup(t *testing.T, s *Server, body string) backup.Options {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handleCreateBackup(rec, httptest.NewRequest("POST", "/api/backups", strings.NewReader(body)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start = %d: %s", rec.Code, rec.Body.String())
	}
	s.queueMu.Lock()
	started := s.queue[len(s.queue)-1].opts
	s.queue = nil
	s.queueMu.Unlock()
	// Forgotten, so that the next start is not taken for a repeat of this one.
	s.jobMu.Lock()
	clear(s.jobs)
	s.jobMu.Unlock()
	return started
}

func rememberedChoices(t *testing.T, s *Server) backup.SavedBackupOptions {
	t.Helper()
	saved, err := s.store.GetSetting(backup.BackupOptionsKey(choicesNode, "app"), "")
	if err != nil {
		t.Fatal(err)
	}
	var choices backup.SavedBackupOptions
	if saved != "" {
		if err := json.Unmarshal([]byte(saved), &choices); err != nil {
			t.Fatal(err)
		}
	}
	return choices
}

const deliberateChoices = `{"node_id":"n1","container_id":"app-id","compression":"max","app_export":true,"save_image":true,"incremental":true,"incremental_full_every":5}`

func TestAShortcutUsesAndKeepsTheRememberedChoices(t *testing.T) {
	shortcuts := map[string]string{
		"a favourite, by name":     `{"node_id":"n1","container_name":"app","stop_app":false}`,
		"the row button, by id":    `{"node_id":"n1","container_id":"app-id","stop_app":false}`,
		"only a destination given": `{"node_id":"n1","container_id":"app-id","destinations":[]}`,
	}
	for name, shortcut := range shortcuts {
		s := choicesServer(t)
		startBackup(t, s, deliberateChoices)
		chosen := rememberedChoices(t, s)

		run := startBackup(t, s, shortcut)

		if run.Compression != "max" || !run.AppExport || !run.SaveImage || !run.CompressionExplicit {
			t.Errorf("%s: the run must use the remembered choices, got compression=%q export=%v image=%v", name, run.Compression, run.AppExport, run.SaveImage)
		}
		if after := rememberedChoices(t, s); after != chosen {
			t.Errorf("%s: the remembered choices changed: %+v, were %+v", name, after, chosen)
		}
	}
}

func TestAnExplicitChoiceReplacesTheRememberedOneEvenWhenItIsFalse(t *testing.T) {
	s := choicesServer(t)
	startBackup(t, s, deliberateChoices)

	run := startBackup(t, s, `{"node_id":"n1","container_id":"app-id","compression":"balanced","app_export":false,"save_image":false,"incremental":false}`)

	if run.Compression != "balanced" || run.AppExport || run.SaveImage {
		t.Errorf("explicit choices must be used: %+v", run)
	}
	want := backup.SavedBackupOptions{Compression: "balanced", IncrementalFullEvery: backup.ClampFullEvery(0)}
	if after := rememberedChoices(t, s); after != want {
		t.Errorf("explicit false must be remembered: %+v, want %+v", after, want)
	}
}

func TestOneStatedChoiceLeavesTheOthersAlone(t *testing.T) {
	s := choicesServer(t)
	startBackup(t, s, deliberateChoices)

	startBackup(t, s, `{"node_id":"n1","container_id":"app-id","save_image":false}`)

	after := rememberedChoices(t, s)
	if after.SaveImage || after.Compression != "max" || !after.AppExport || !after.Incremental {
		t.Errorf("only the stated choice may change: %+v", after)
	}
}

// The mount selection: left out, the engine uses what is remembered; an empty
// list is a deliberate "no mounts" and is passed on as one.
func TestAnOmittedMountSelectionIsNotAnEmptyOne(t *testing.T) {
	s := choicesServer(t)

	if omitted := startBackup(t, s, `{"node_id":"n1","container_id":"app-id"}`); omitted.IncludeMounts != nil {
		t.Errorf("no mount selection was sent, so none may be passed on: %#v", omitted.IncludeMounts)
	}
	empty := startBackup(t, s, `{"node_id":"n1","container_id":"app-id","mounts":[]}`)
	if empty.IncludeMounts == nil || len(empty.IncludeMounts) != 0 {
		t.Errorf("a deliberate empty selection must stay an empty list: %#v", empty.IncludeMounts)
	}
}
