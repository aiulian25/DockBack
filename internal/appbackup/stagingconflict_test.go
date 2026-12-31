package appbackup

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"dockback/internal/store"
)

// Two application backups staged for one restart (the audit's fixture). Both
// requests used to be told they had succeeded, and the restart applied only the
// later one.

const stagedMarkerKey = "fixture.marker"

// archiveHolding is a valid application backup whose catalog holds marker.
func archiveHolding(t *testing.T, key []byte, marker string) []byte {
	t.Helper()
	source, err := store.Open(filepath.Join(t.TempDir(), "dockback.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := source.SetSetting(stagedMarkerKey, marker); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(t.TempDir(), "snap.db")
	if err := source.SnapshotTo(snapshot); err != nil {
		t.Fatal(err)
	}
	source.Close()
	var archive bytes.Buffer
	if err := Create(&archive, snapshot, key, Manifest{Format: Format, Version: Version, AppVersion: "test", KeyFingerprint: "fp"}); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

func appliedMarker(t *testing.T, dataDir string) string {
	t.Helper()
	if err := store.ApplyPendingRestore(dataDir); err != nil {
		t.Fatal(err)
	}
	applied, err := store.Open(filepath.Join(dataDir, "dockback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer applied.Close()
	marker, _ := applied.GetSetting(stagedMarkerKey, "")
	return marker
}

func stagingLeftovers(t *testing.T, dataDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp") || strings.HasPrefix(entry.Name(), "compat-") {
			found = append(found, entry.Name())
		}
	}
	return found
}

func stagingKey() []byte {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return key
}

func TestOnlyTheFirstOfTwoStagedBackupsIsAcceptedAndApplied(t *testing.T) {
	key := stagingKey()
	earlier, later := archiveHolding(t, key, "earlier backup"), archiveHolding(t, key, "later backup")
	dataDir, tmpDir := t.TempDir(), t.TempDir()

	if _, err := Restore(bytes.NewReader(earlier), key, dataDir, tmpDir); err != nil {
		t.Fatalf("the first restore: %v", err)
	}
	_, err := Restore(bytes.NewReader(later), key, dataDir, tmpDir)

	if !errors.Is(err, store.ErrRestoreAlreadyStaged) {
		t.Fatalf("the second, different restore must be refused, got %v", err)
	}
	if left := stagingLeftovers(t, dataDir); len(left) != 0 {
		t.Fatalf("the refused restore left files in the data folder: %v", left)
	}
	if applied := appliedMarker(t, dataDir); applied != "earlier backup" {
		t.Fatalf("the restart applied %q; the accepted restore was the earlier backup", applied)
	}
}

func TestTheSameBackupStagedTwiceIsAcceptedBothTimes(t *testing.T) {
	key := stagingKey()
	archive := archiveHolding(t, key, "the one backup")
	dataDir, tmpDir := t.TempDir(), t.TempDir()

	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := Restore(bytes.NewReader(archive), key, dataDir, tmpDir); err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}
	if applied := appliedMarker(t, dataDir); applied != "the one backup" {
		t.Fatalf("applied %q", applied)
	}
}

// A restore that fails on the way (here: the wrong key) holds nothing, so the
// next request is not turned away by it.
func TestAFailedRestoreDoesNotHoldTheSlot(t *testing.T) {
	key := stagingKey()
	archive := archiveHolding(t, key, "the good backup")
	dataDir, tmpDir := t.TempDir(), t.TempDir()

	if _, err := Restore(bytes.NewReader(archive), stagingKey(), dataDir, tmpDir); err == nil {
		t.Fatal("a restore with the wrong key should fail")
	}
	if left := stagingLeftovers(t, dataDir); len(left) != 0 {
		t.Fatalf("the failed restore left files in the data folder: %v", left)
	}
	if _, err := Restore(bytes.NewReader(archive), key, dataDir, tmpDir); err != nil {
		t.Fatalf("the restore after a failed one: %v", err)
	}
	if applied := appliedMarker(t, dataDir); applied != "the good backup" {
		t.Fatalf("applied %q", applied)
	}
}

func TestOfTwoBackupsStagedAtOnceOneIsAcceptedAndItIsTheOneApplied(t *testing.T) {
	key := stagingKey()
	markers := []string{"backup one", "backup two", "backup three", "backup four"}
	archives := make([][]byte, len(markers))
	for index, marker := range markers {
		archives[index] = archiveHolding(t, key, marker)
	}
	dataDir, tmpDir := t.TempDir(), t.TempDir()
	released := make(chan struct{})
	outcomes := make([]error, len(markers))
	var finished sync.WaitGroup
	for index := range archives {
		finished.Add(1)
		go func() {
			defer finished.Done()
			<-released
			_, outcomes[index] = Restore(bytes.NewReader(archives[index]), key, dataDir, tmpDir)
		}()
	}

	close(released)
	finished.Wait()

	accepted := -1
	for index, outcome := range outcomes {
		if outcome != nil && !errors.Is(outcome, store.ErrRestoreAlreadyStaged) {
			t.Fatalf("request %d: %v", index, outcome)
		}
		if outcome != nil {
			continue
		}
		if accepted != -1 {
			t.Fatalf("requests %d and %d were both accepted", accepted, index)
		}
		accepted = index
	}
	if accepted == -1 {
		t.Fatal("no request was accepted")
	}
	if left := stagingLeftovers(t, dataDir); len(left) != 0 {
		t.Fatalf("files left in the data folder: %v", left)
	}
	if applied := appliedMarker(t, dataDir); applied != markers[accepted] {
		t.Fatalf("%q was accepted and the restart applied %q", markers[accepted], applied)
	}
}
