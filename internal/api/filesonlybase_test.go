package api

import (
	"context"
	"testing"
)

// FIX-031: a files-only restore writes project files, so it is told the base
// folder the plan showed, like a host reconstruction.
func TestAFilesOnlyRestoreTakesTheBaseFolderItWasGiven(t *testing.T) {
	s := &Server{store: testStore(t)}
	ctx := context.Background()
	const reviewed = "/srv/demo"

	filesOnly, err := s.parseCrossRestoreParams(ctx, crossRestoreInput{FilesOnly: true, HostBaseDir: reviewed}, "n1", "n1", "blog")
	if err != nil || filesOnly.HostBaseDir != reviewed {
		t.Fatalf("files-only: base folder %q err=%v, want %q", filesOnly.HostBaseDir, err, reviewed)
	}
	if filesOnly.ReconstructHost {
		t.Error("a files-only restore is not turned into a host reconstruction")
	}
	reconstruct, err := s.parseCrossRestoreParams(ctx, crossRestoreInput{ReconstructHost: true, HostBaseDir: reviewed}, "n1", "n1", "blog")
	if err != nil || reconstruct.HostBaseDir != filesOnly.HostBaseDir {
		t.Errorf("both modes must use the same folder: %q and %q", reconstruct.HostBaseDir, filesOnly.HostBaseDir)
	}
	neither, err := s.parseCrossRestoreParams(ctx, crossRestoreInput{HostBaseDir: reviewed}, "n1", "n1", "blog")
	if err != nil || neither.HostBaseDir != "" {
		t.Errorf("a restore that writes no project files takes no base folder: %q", neither.HostBaseDir)
	}
}
