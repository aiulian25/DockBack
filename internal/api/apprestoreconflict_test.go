package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dockback/internal/appbackup"
	"dockback/internal/store"
)

// A second, different application restore asked for while one is waiting for its
// restart is answered as a conflict, and the one that was accepted is the one
// the restart applies.

const restoredMarkerKey = "fixture.marker"

// storedAppBackup writes a valid application backup whose catalog holds marker
// into the server's backup folder and returns its file name.
func storedAppBackup(t *testing.T, s *Server, marker string) string {
	t.Helper()
	source, err := store.Open(filepath.Join(t.TempDir(), "dockback.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := source.SetSetting(restoredMarkerKey, marker); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(t.TempDir(), "snap.db")
	if err := source.SnapshotTo(snapshot); err != nil {
		t.Fatal(err)
	}
	source.Close()
	var archive bytes.Buffer
	manifest := appbackup.Manifest{Format: appbackup.Format, Version: appbackup.Version, AppVersion: "test", KeyFingerprint: "fp"}
	if err := appbackup.Create(&archive, snapshot, s.cfg.EncryptionKey, manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.appBackupDir(), 0o750); err != nil {
		t.Fatal(err)
	}
	name := appbackup.NewName(time.Now())
	if err := os.WriteFile(filepath.Join(s.appBackupDir(), name), archive.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

func restoreStoredAppBackup(s *Server, name string) *httptest.ResponseRecorder {
	body := `{"file":"` + name + `","password":"` + rsPassword + `"}`
	rec := httptest.NewRecorder()
	s.handleAppBackupRestoreLocal(rec, withSession(httptest.NewRequest(http.MethodPost, "/api/app-backup/restore-local", strings.NewReader(body))))
	return rec
}

func TestASecondAppRestoreBeforeTheRestartIsAConflict(t *testing.T) {
	s := appRestoreServer(t)
	s.cfg.DataDir = t.TempDir()
	s.restartCh = make(chan struct{}, 1)
	first := storedAppBackup(t, s, "the first backup")
	second := storedAppBackup(t, s, "the second backup")

	accepted := restoreStoredAppBackup(s, first)
	refused := restoreStoredAppBackup(s, second)

	if accepted.Code != http.StatusOK || !strings.Contains(accepted.Body.String(), "restarting") {
		t.Fatalf("the first restore: %d %s", accepted.Code, accepted.Body.String())
	}
	if refused.Code != http.StatusConflict || !strings.Contains(refused.Body.String(), "already staged") {
		t.Fatalf("the second restore must be a conflict that says why: %d %s", refused.Code, refused.Body.String())
	}
	if err := store.ApplyPendingRestore(s.cfg.DataDir); err != nil {
		t.Fatal(err)
	}
	applied, err := store.Open(filepath.Join(s.cfg.DataDir, "dockback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer applied.Close()
	if marker, _ := applied.GetSetting(restoredMarkerKey, ""); marker != "the first backup" {
		t.Fatalf("the restart applied %q; the restore answered with success was the first backup", marker)
	}
}

func TestTheSameAppRestoreAskedForTwiceIsAcceptedTwice(t *testing.T) {
	s := appRestoreServer(t)
	s.cfg.DataDir = t.TempDir()
	s.restartCh = make(chan struct{}, 1)
	name := storedAppBackup(t, s, "the one backup")

	for attempt := 1; attempt <= 2; attempt++ {
		if rec := restoreStoredAppBackup(s, name); rec.Code != http.StatusOK {
			t.Fatalf("attempt %d: %d %s", attempt, rec.Code, rec.Body.String())
		}
	}
}
