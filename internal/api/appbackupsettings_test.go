package api

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"dockback/internal/appbackup"
	"dockback/internal/backup"
	"dockback/internal/crypto"
	"dockback/internal/store"
)

// FIX-019. An application backup made before a key rotation must come back with
// settings the current key can use, not only with a database that opens. Each is
// restored here into its own empty data directory, opened as the app would open
// it, and asked for a saved destination.

const (
	savedDestination = "d-nas"
	savedSecret      = `{"path":"/mnt/nas/backups","password":"fixture-only"}`
)

type rotationOutcome struct {
	AppBackups map[string]int `json:"app_backups"`
	Warnings   []string       `json:"warnings"`
}

// settingsServer is a rotation test server with one destination saved, sealed
// with its current key.
func settingsServer(t *testing.T) *Server {
	t.Helper()
	s := rotateTestServer(t)
	s.cfg.TmpDir = t.TempDir()
	sealed, err := crypto.SealString(savedSecret, s.cfg.EncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateDestination(&store.Destination{ID: savedDestination, Name: "NAS", Type: "local", Enabled: true, ConfigEnc: sealed}); err != nil {
		t.Fatal(err)
	}
	return s
}

func appBackupNow(t *testing.T, s *Server) string {
	t.Helper()
	entry, err := s.createAppBackup("admin")
	if err != nil {
		t.Fatal(err)
	}
	return entry.File
}

func rotate(t *testing.T, s *Server, next []byte) rotationOutcome {
	t.Helper()
	rec := postRotate(s, s.cfg.EncryptionKey, next)
	if rec.Code != 200 {
		t.Fatalf("rotation: %d %s", rec.Code, rec.Body)
	}
	var out rotationOutcome
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// restoredDestination restores one stored application backup into an empty data
// directory, opens it as startup would, and reads the saved destination with key.
func restoredDestination(t *testing.T, s *Server, file string, key []byte) (string, error) {
	t.Helper()
	if err := appbackup.VerifyFile(s.appBackupDir(), file, key, s.cfg.TmpDir); err != nil {
		t.Fatalf("%s does not verify: %v", file, err)
	}
	dataDir := t.TempDir()
	if _, err := appbackup.RestoreFile(s.appBackupDir(), file, key, dataDir, s.cfg.TmpDir); err != nil {
		t.Fatalf("%s does not stage: %v", file, err)
	}
	if err := store.ApplyPendingRestore(dataDir); err != nil {
		t.Fatalf("%s does not apply: %v", file, err)
	}
	restored, err := store.Open(filepath.Join(dataDir, "dockback.db"))
	if err != nil {
		t.Fatalf("%s does not open: %v", file, err)
	}
	defer restored.Close()
	dest, err := restored.GetDestination(savedDestination)
	if err != nil {
		t.Fatalf("%s lost the destination row: %v", file, err)
	}
	return crypto.OpenString(dest.ConfigEnc, key)
}

func TestAnEarlierApplicationBackupKeepsUsableSettingsAcrossRotations(t *testing.T) {
	s := settingsServer(t)
	earlier := appBackupNow(t, s)

	first := rotate(t, s, otherKey(0xA1))

	if first.AppBackups["rewrapped"] != 1 || first.AppBackups["settings_carried"] != 1 || first.AppBackups["settings_left"] != 0 {
		t.Fatalf("the earlier backup must be moved and its settings carried: %+v %v", first.AppBackups, first.Warnings)
	}
	stored, err := appbackup.List(s.appBackupDir())
	if err != nil || len(stored) != 2 {
		t.Fatalf("the earlier backup and the fresh one must both be stored: %d %v", len(stored), err)
	}
	for _, entry := range stored {
		got, err := restoredDestination(t, s, entry.File, s.cfg.EncryptionKey)
		if err != nil || got != savedSecret {
			t.Errorf("%s restores, but its saved destination does not open with the current key: %q %v", entry.File, got, err)
		}
	}

	rotate(t, s, otherKey(0xB2))

	if got, err := restoredDestination(t, s, earlier, s.cfg.EncryptionKey); err != nil || got != savedSecret {
		t.Errorf("after a second rotation the earliest backup's destination does not open: %q %v", got, err)
	}
	if ok, detail := s.runAppBackupDrill(); !ok {
		t.Errorf("the drill must pass on a backup whose settings are usable: %s", detail)
	}
}

// A backup whose envelope was moved by an earlier version, with the credentials
// inside still on the key before that, cannot be carried: that key is not part of
// this rotation. It is named, stays restorable, and a drill of it says why it is
// not enough.
func TestABackupWhoseSettingsAreOnAnOlderKeyIsNamedNotPassed(t *testing.T) {
	s := settingsServer(t)
	original := s.cfg.EncryptionKey
	stale := appBackupNow(t, s)
	// What a rotation used to do: move the envelope and the live catalog, and
	// leave the copy inside the backup on the old key.
	interim := otherKey(0xC3)
	if res := s.engine.RewrapAppBackups(t.Context(), s.appBackupDir(), original, interim); res.Rewrapped != 1 {
		t.Fatalf("fixture: %+v", res)
	}
	if left := s.resealCatalog(nil, original, interim); left.failures() != 0 {
		t.Fatalf("fixture: %+v", left)
	}
	s.cfg.EncryptionKey = interim
	s.engine.SetKey(interim, backup.KeyFingerprint(interim))

	if err := settingsOpenWith(s.appBackupDir(), stale, s.cfg.TmpDir, interim); err == nil || !strings.Contains(err.Error(), "destination NAS") {
		t.Fatalf("a backup with credentials on another key must fail the settings check and name them: %v", err)
	}
	if ok, detail := s.runAppBackupDrill(); ok || !strings.Contains(detail, "no longer uses") {
		t.Errorf("the drill must not pass on a database that only opens: ok=%v %s", ok, detail)
	}

	out := rotate(t, s, otherKey(0xD4))

	if out.AppBackups["settings_left"] != 1 || !strings.Contains(strings.Join(out.Warnings, "\n"), stale) {
		t.Errorf("the rotation must name the backup it could not carry: %+v %v", out.AppBackups, out.Warnings)
	}
	if err := appbackup.VerifyFile(s.appBackupDir(), stale, s.cfg.EncryptionKey, s.cfg.TmpDir); err != nil {
		t.Errorf("a backup that was not carried must be left restorable: %v", err)
	}
	if got, err := restoredDestination(t, s, stale, s.cfg.EncryptionKey); err == nil {
		t.Errorf("fixture expectation: its destination should still need the original key, got %q", got)
	}
}

func TestARotationRunAgainDoesNotReportCarriedBackups(t *testing.T) {
	s := settingsServer(t)
	appBackupNow(t, s)
	previous := s.cfg.EncryptionKey
	next := otherKey(0xE5)
	rotate(t, s, next)

	carried, left := s.carryStoredAppBackupSettings(1, previous, next)

	if len(left) != 0 {
		t.Errorf("backups already carried were reported as left on another key: %v (carried %d)", left, carried)
	}
}
