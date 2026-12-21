package backup

import (
	"context"
	"errors"
	"testing"

	"dockback/internal/dockercli"
	"dockback/internal/store"
	"github.com/docker/docker/api/types"
)

// A workload chooses its own mount destinations. One at /-C is never offered for
// capture, and the other mounts still are.
func TestAMountThatReadsAsAnOptionIsNeverACandidate(t *testing.T) {
	mounts := []types.MountPoint{
		{Type: "volume", Name: "dash", Destination: "/-C", RW: true},
		{Type: "volume", Name: "data", Destination: "/data", RW: true},
	}
	got := candidateMounts(mounts)
	if len(got) != 1 || got[0].Destination != "/data" {
		t.Fatalf("want only /data offered, got %+v", got)
	}
}

// Backups taken before this fix may already hold such an archive. Their files are
// refused; every other backup restores as before.
func TestABackupThatCapturedAnOptionIsNotRestored(t *testing.T) {
	poisoned := &Manifest{Volumes: []VolumeRef{{Destination: "/-C"}, {Destination: "/data"}, {Destination: "/hostcron", Type: "bind"}}}
	if err := capturedThroughAnOption(poisoned); !errors.Is(err, dockercli.ErrMountReadsAsOption) {
		t.Fatalf("want the backup refused, got %v", err)
	}
	clean := &Manifest{Volumes: []VolumeRef{{Destination: "/data"}, {Destination: "/data/-C"}}}
	if err := capturedThroughAnOption(clean); err != nil {
		t.Fatalf("a clean backup was refused: %v", err)
	}
	if err := capturedThroughAnOption(nil); err != nil {
		t.Fatalf("no manifest: %v", err)
	}
}

// The refusal comes before the container is stopped or anything is written: the
// restore never reaches Docker, so there is none here.
func TestARestoreRefusesTheFilesBeforeTouchingTheTarget(t *testing.T) {
	var logged []string
	engine := &Engine{Log: func(_, level, message string) { logged = append(logged, level+" "+message) }}
	poisoned := &Manifest{Volumes: []VolumeRef{{Destination: "/-C"}, {Destination: "/hostcron", Type: "bind"}}}
	err := engine.restoreFiles(context.Background(), nil, &store.Backup{ID: "b1"}, poisoned, RestoreOptions{Volumes: true})
	if !errors.Is(err, dockercli.ErrMountReadsAsOption) {
		t.Fatalf("want the restore refused, got %v", err)
	}
	if len(logged) != 1 {
		t.Fatalf("want the refusal in the run log, got %v", logged)
	}
}
