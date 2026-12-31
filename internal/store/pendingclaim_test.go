package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Only one restore can be waiting for the restart that applies it. These stage
// restores the way a request does, a private file then a claim, and check which
// one the next start would apply.

const (
	firstStaged  = "the restore that was accepted first"
	secondStaged = "a different restore asked for afterwards"
)

// stageRestore builds a catalog holding marker in a private staging file and
// claims the pending slot with it, as one restore request does.
func stageRestore(t *testing.T, dataDir, marker string) error {
	t.Helper()
	staging, err := NewRestoreStagingFile(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	staged := staging.Name()
	staging.Close()
	defer DiscardRestoreStagingFile(staged)
	built := filepath.Join(t.TempDir(), "built.db")
	catalogWith(t, built, marker)
	content, err := os.ReadFile(built)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return ClaimPendingRestore(dataDir, staged)
}

func stagingFilesIn(t *testing.T, dataDir string) []string {
	t.Helper()
	var found []string
	for _, name := range leftovers(t, dataDir) {
		if strings.HasSuffix(name, ".tmp") || strings.Contains(name, ".tmp-") {
			found = append(found, name)
		}
	}
	return found
}

func dataDirWithALiveCatalog(t *testing.T) string {
	t.Helper()
	dataDir := t.TempDir()
	catalogWith(t, filepath.Join(dataDir, liveDBName), liveMarker)
	return dataDir
}

func TestASecondDifferentRestoreIsRefusedAndTheFirstIsApplied(t *testing.T) {
	dataDir := dataDirWithALiveCatalog(t)
	if err := stageRestore(t, dataDir, firstStaged); err != nil {
		t.Fatalf("the first restore: %v", err)
	}

	err := stageRestore(t, dataDir, secondStaged)

	if !errors.Is(err, ErrRestoreAlreadyStaged) {
		t.Fatalf("a second, different restore must be refused, got %v", err)
	}
	if left := stagingFilesIn(t, dataDir); len(left) != 0 {
		t.Fatalf("the refused request left files behind: %v", left)
	}
	if err := ApplyPendingRestore(dataDir); err != nil {
		t.Fatal(err)
	}
	if applied := markerIn(t, dataDir); applied != firstStaged {
		t.Fatalf("the restart applied %q; the restore that was accepted is %q", applied, firstStaged)
	}
}

// The same backup asked for again, by a retry or a second click, is the same
// request: it is accepted and nothing changes.
func TestTheSameRestoreAskedForAgainIsAccepted(t *testing.T) {
	dataDir := dataDirWithALiveCatalog(t)
	built := filepath.Join(t.TempDir(), "built.db")
	catalogWith(t, built, firstStaged)
	content, err := os.ReadFile(built)
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		staging, err := NewRestoreStagingFile(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		staging.Close()
		if err := os.WriteFile(staging.Name(), content, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ClaimPendingRestore(dataDir, staging.Name()); err != nil {
			t.Fatalf("attempt %d of the same restore: %v", attempt, err)
		}
	}
	if left := stagingFilesIn(t, dataDir); len(left) != 0 {
		t.Fatalf("files left behind: %v", left)
	}
	if err := ApplyPendingRestore(dataDir); err != nil {
		t.Fatal(err)
	}
	if applied := markerIn(t, dataDir); applied != firstStaged {
		t.Fatalf("applied %q", applied)
	}
}

// Many requests at once, each for a different backup, all held at the same point
// and let go together. Exactly one is accepted, and it is the one applied.
func TestOfManyRestoresAtOnceExactlyOneIsAcceptedAndApplied(t *testing.T) {
	dataDir := dataDirWithALiveCatalog(t)
	const requests = 8
	markers := make([]string, requests)
	stagedFiles := make([]string, requests)
	for index := range markers {
		markers[index] = "restore number " + string(rune('A'+index))
		staging, err := NewRestoreStagingFile(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		staging.Close()
		built := filepath.Join(t.TempDir(), "built.db")
		catalogWith(t, built, markers[index])
		content, err := os.ReadFile(built)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(staging.Name(), content, 0o600); err != nil {
			t.Fatal(err)
		}
		stagedFiles[index] = staging.Name()
	}
	released := make(chan struct{})
	outcomes := make([]error, requests)
	var finished sync.WaitGroup
	for index := range stagedFiles {
		finished.Add(1)
		go func() {
			defer finished.Done()
			<-released
			outcomes[index] = ClaimPendingRestore(dataDir, stagedFiles[index])
		}()
	}

	close(released)
	finished.Wait()

	accepted := -1
	for index, outcome := range outcomes {
		if outcome == nil {
			if accepted != -1 {
				t.Fatalf("requests %d and %d were both accepted", accepted, index)
			}
			accepted = index
			continue
		}
		if !errors.Is(outcome, ErrRestoreAlreadyStaged) {
			t.Fatalf("request %d: %v", index, outcome)
		}
	}
	if accepted == -1 {
		t.Fatal("no request was accepted")
	}
	if left := stagingFilesIn(t, dataDir); len(left) != 0 {
		t.Fatalf("files left behind: %v", left)
	}
	if err := ApplyPendingRestore(dataDir); err != nil {
		t.Fatal(err)
	}
	if applied := markerIn(t, dataDir); applied != markers[accepted] {
		t.Fatalf("request %d was told it was accepted (%q) and the restart applied %q", accepted, markers[accepted], applied)
	}
}

// A restore staged by an earlier version is a plain restore.db. It is still the
// one applied, and it still holds the slot.
func TestARestoreStagedByAnEarlierVersionStillAppliesAndHoldsTheSlot(t *testing.T) {
	dataDir := dataDirWith(t)

	if err := stageRestore(t, dataDir, secondStaged); !errors.Is(err, ErrRestoreAlreadyStaged) {
		t.Fatalf("want the earlier staged restore kept, got %v", err)
	}
	if err := ApplyPendingRestore(dataDir); err != nil {
		t.Fatal(err)
	}
	if applied := markerIn(t, dataDir); applied != stagedMarker {
		t.Fatalf("applied %q", applied)
	}
}

// The process stopped while a restore was still being built. Its file is not a
// pending restore: the next start removes it and applies nothing.
func TestAnAbandonedStagingFileIsClearedAtStartAndNeverApplied(t *testing.T) {
	dataDir := dataDirWithALiveCatalog(t)
	staging, err := NewRestoreStagingFile(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	staging.Close()
	legacy := filepath.Join(dataDir, legacyStagingName)
	for _, path := range []string{staging.Name(), legacy} {
		if err := os.WriteFile(path, []byte("half a database"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := ApplyPendingRestore(dataDir); err != nil {
		t.Fatal(err)
	}

	if left := stagingFilesIn(t, dataDir); len(left) != 0 {
		t.Fatalf("abandoned staging files survived a start: %v", left)
	}
	if applied := markerIn(t, dataDir); applied != liveMarker {
		t.Fatalf("an abandoned file changed the catalog: %q", applied)
	}
}

// After the restart has applied the accepted restore, the slot is free again.
func TestTheSlotIsFreeAgainOnceTheRestoreWasApplied(t *testing.T) {
	dataDir := dataDirWithALiveCatalog(t)
	if err := stageRestore(t, dataDir, firstStaged); err != nil {
		t.Fatal(err)
	}
	if err := ApplyPendingRestore(dataDir); err != nil {
		t.Fatal(err)
	}

	if err := stageRestore(t, dataDir, secondStaged); err != nil {
		t.Fatalf("a restore after the previous one was applied: %v", err)
	}
	if err := ApplyPendingRestore(dataDir); err != nil {
		t.Fatal(err)
	}
	if applied := markerIn(t, dataDir); applied != secondStaged {
		t.Fatalf("applied %q", applied)
	}
}
