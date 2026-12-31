package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"dockback/internal/backup"
	"dockback/internal/config"
	"dockback/internal/store"
)

// "ml" skips a folder it shares with "server" and records server as the one
// that captures it. What the grade and the runbook then say about ml's backup
// depends on what server's backups are worth now.

const (
	coverShared = "/srv/photos/upload"
	coverMount  = "/usr/src/app/upload"
)

// localAndOffsite is a backup with a healthy copy off the machine, so that
// nothing but the shared folder decides its grade.
const localAndOffsite = `[{"kind":"local","name":"local","type":"local"},{"kind":"dest","dest_id":"d1","name":"nas","type":"smb"}]`

func coverServer(t *testing.T, ownerVerified string) *Server {
	t.Helper()
	catalog := testStore(t)
	s := &Server{store: catalog, cfg: &config.Config{BackupsDir: t.TempDir()}, engine: &backup.Engine{Store: catalog, Log: func(string, string, string) {}}}
	if err := catalog.UpsertNode(&store.Node{ID: "n1", Name: "node-one"}); err != nil {
		t.Fatal(err)
	}
	owner := backup.Manifest{BackupID: "owner-1", TargetName: "server", CipherSHA256: "sha-owner",
		Volumes: []backup.VolumeRef{{Destination: coverMount, Type: "bind", Source: coverShared}}}
	sibling := backup.Manifest{BackupID: "ml-1", TargetName: "ml", CipherSHA256: "sha-ml",
		Volumes:       []backup.VolumeRef{{Name: "models", Destination: "/models", Type: "volume"}},
		SkippedMounts: []backup.SkippedMount{{Destination: coverMount, Type: "bind", Source: coverShared, Reason: "shared with server", CoveredBy: "server"}}}
	for _, row := range []struct {
		manifest backup.Manifest
		verified string
	}{{owner, ownerVerified}, {sibling, "verified"}} {
		stored, err := json.Marshal(row.manifest)
		if err != nil {
			t.Fatal(err)
		}
		made := &store.Backup{ID: row.manifest.BackupID, NodeID: "n1", TargetName: row.manifest.TargetName, Status: "success", Verified: row.verified,
			ManifestJSON: string(stored), CipherSHA256: row.manifest.CipherSHA256, StorageKey: "k/" + row.manifest.BackupID, LocationsJSON: localAndOffsite,
			CreatedAt: time.Now().Add(-time.Hour).Unix(), CompletedAt: time.Now().Add(-time.Hour).Unix()}
		if err := catalog.CreateBackup(made); err != nil {
			t.Fatal(err)
		}
		if err := catalog.UpdateBackup(made); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func gradedSibling(t *testing.T, s *Server) *store.Backup {
	t.Helper()
	row, err := s.store.GetBackup("ml-1")
	if err != nil {
		t.Fatal(err)
	}
	s.annotateConfidence(row, map[string]*store.Drill{}, map[string]*store.Standby{}, s.engine.NewCoverReview())
	return row
}

func runbookOf(t *testing.T, s *Server, container string) runbookService {
	t.Helper()
	services, err := s.nodeRestorePlan("n1")
	if err != nil {
		t.Fatal(err)
	}
	for _, service := range services {
		if service.Container == container {
			return service
		}
	}
	t.Fatalf("%s is not in the runbook: %+v", container, services)
	return runbookService{}
}

func TestASharedFolderWhoseOwnerVerifiedIsNotMissing(t *testing.T) {
	s := coverServer(t, "verified")

	graded := gradedSibling(t, s)
	for _, reason := range graded.Confidence.Reasons {
		if strings.Contains(reason, "PARTIAL") {
			t.Fatalf("a folder its owner holds in a verified backup is not missing: %q", reason)
		}
	}
	service := runbookOf(t, s, "ml")
	if service.Partial {
		t.Fatal("the runbook calls the backup partial")
	}
	notes := strings.Join(service.Notes, "\n")
	if !strings.Contains(notes, "is captured via server's backups") || strings.Contains(notes, "NOT in this backup") {
		t.Fatalf("the runbook should send the reader to the owner: %s", notes)
	}
}

func TestASharedFolderWhoseOwnerFailedVerificationIsMissing(t *testing.T) {
	for ownerState, said := range map[string]string{
		"failed": "server's backups that hold it did not pass verification",
		"":       "server's backups that hold it have not been verified yet",
	} {
		t.Run("owner "+ownerState, func(t *testing.T) {
			s := coverServer(t, ownerState)

			graded := gradedSibling(t, s)
			control := gradedSibling(t, coverServer(t, "verified"))
			reasons := strings.Join(graded.Confidence.Reasons, "\n")
			if !strings.Contains(reasons, "PARTIAL") || !strings.Contains(reasons, coverMount) || !strings.Contains(reasons, said) {
				t.Fatalf("the grade must say the folder is missing and why: %s", reasons)
			}
			if graded.Confidence.Grade == control.Confidence.Grade {
				t.Fatalf("the grade is %q either way", graded.Confidence.Grade)
			}

			service := runbookOf(t, s, "ml")
			if !service.Partial {
				t.Fatal("the runbook does not call the backup partial")
			}
			notes := strings.Join(service.Notes, "\n")
			if strings.Contains(notes, "restore it from there; it is not missing") {
				t.Fatalf("the runbook still sends the reader to an owner with no usable backup: %s", notes)
			}
			if !strings.Contains(notes, "is NOT in this backup, and it is not covered elsewhere") || !strings.Contains(notes, said) {
				t.Fatalf("the runbook must say the folder is not covered and why: %s", notes)
			}
		})
	}
}

func TestASharedFolderWhoseOwnerIsGoneIsMissing(t *testing.T) {
	s := coverServer(t, "verified")
	if err := s.store.DeleteBackup("owner-1"); err != nil {
		t.Fatal(err)
	}

	reasons := strings.Join(gradedSibling(t, s).Confidence.Reasons, "\n")

	if !strings.Contains(reasons, "PARTIAL") || !strings.Contains(reasons, "no backup of server holds it any more") {
		t.Fatalf("%s", reasons)
	}
}

// The list's own summary is built from the same settled manifest.
func TestTheListSummaryFollowsTheSameJudgement(t *testing.T) {
	for ownerState, wantPartial := range map[string]bool{"verified": false, "failed": true} {
		s := coverServer(t, ownerState)
		row, err := s.store.GetBackup("ml-1")
		if err != nil {
			t.Fatal(err)
		}
		manifest, locations := s.annotateConfidence(row, map[string]*store.Drill{}, map[string]*store.Standby{}, s.engine.NewCoverReview())
		summarizeListRow(row, manifest, locations)
		if row.Summary.Partial != wantPartial {
			t.Errorf("owner %q: the list shows partial=%v, want %v", ownerState, row.Summary.Partial, wantPartial)
		}
	}
}
