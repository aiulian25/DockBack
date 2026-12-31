package backup

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

// FIX-018. A file read from an incremental backup is the file as that generation
// has it. One the generation deleted, or replaced by something that is not a
// file, is not in it, however many older generations still store its bytes: the
// read used to walk back and hand those bytes over.

const (
	oldFile       = "data/old"
	oldContent    = "old"
	currentFile   = "data/current"
	stayedFile    = "data/stayed"
	typeChanged   = "data/was-a-file"
	tombstoneNode = "n1"
)

// tombstoneChain is a full backup, then a delta that deletes oldFile, turns
// typeChanged into a folder, adds currentFile and leaves stayedFile as it was;
// then a second delta that brings oldFile back with new contents.
func tombstoneChain(t *testing.T) (e *Engine, full, deleted, recreated string) {
	t.Helper()
	e = synthEngine(t)
	base := mkChainGen(t, e, "tombfull0001", "", "", 0,
		map[string][]byte{oldFile: []byte(oldContent), stayedFile: []byte("same"), typeChanged: []byte("file")}, []string{"data"},
		idxOf(fe(oldFile, 3, 100), fe(stayedFile, 4, 100), fe(typeChanged, 4, 100)), nil)
	delta := mkChainGen(t, e, "tombdelta001", base.ID, base.CipherSHA256, 1,
		map[string][]byte{currentFile: []byte("new")}, []string{typeChanged},
		idxOf(fe(currentFile, 3, 200), fe(stayedFile, 4, 100)), []string{oldFile, typeChanged})
	again := mkChainGen(t, e, "tombdelta002", delta.ID, delta.CipherSHA256, 2,
		map[string][]byte{oldFile: []byte("reborn")}, nil,
		idxOf(fe(currentFile, 3, 200), fe(stayedFile, 4, 100), fe(oldFile, 6, 300)), nil)
	return e, base.ID, delta.ID, again.ID
}

func extract(t *testing.T, e *Engine, backupID, name string) (string, error) {
	t.Helper()
	b, err := e.Store.GetBackup(backupID)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = e.ExtractOne(context.Background(), b, "", name, &out)
	return out.String(), err
}

func TestAFileDeletedByTheSelectedGenerationIsNotExtracted(t *testing.T) {
	e, _, deleted, _ := tombstoneChain(t)
	for _, name := range []string{oldFile, typeChanged, "data/never-existed"} {
		got, err := extract(t, e, deleted, name)
		if !errors.Is(err, ErrEntryNotFound) || got != "" {
			t.Errorf("%s is not in this generation: want not found and no output, got %q %v", name, got, err)
		}
	}
}

func TestFilesTheGenerationHoldsAreStillExtracted(t *testing.T) {
	e, full, deleted, recreated := tombstoneChain(t)
	cases := []struct {
		name, generation, file, want string
	}{
		{"added by this generation", deleted, currentFile, "new"},
		{"unchanged since the full backup", deleted, stayedFile, "same"},
		{"the full backup still has what was deleted later", full, oldFile, oldContent},
		{"deleted, then created again", recreated, oldFile, "reborn"},
		{"unchanged across two deltas", recreated, stayedFile, "same"},
	}
	for _, tc := range cases {
		got, err := extract(t, e, tc.generation, tc.file)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q %v, want %q", tc.name, got, err, tc.want)
		}
	}
}

func TestTheListingAndTheReadAgree(t *testing.T) {
	e, _, deleted, _ := tombstoneChain(t)
	b, err := e.Store.GetBackup(deleted)
	if err != nil {
		t.Fatal(err)
	}
	listed, err := e.ListEntries(context.Background(), b, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range listed {
		if _, err := extract(t, e, deleted, entry.Name); err != nil {
			t.Errorf("%s is listed but cannot be read: %v", entry.Name, err)
		}
	}
	if len(listed) != 2 {
		t.Errorf("the generation lists %d files, want the two it holds", len(listed))
	}
}

func TestADeletedFileIsNotWrittenBackIntoAContainer(t *testing.T) {
	e, _, deleted, _ := tombstoneChain(t)
	daemon := &scriptedDaemon{inspects: []answer{inspectRunning}}
	e.Reg = daemon.registry(t, tombstoneNode)
	b, err := e.Store.GetBackup(deleted)
	if err != nil {
		t.Fatal(err)
	}

	err = e.RestoreOneFile(context.Background(), b, "", oldFile, tombstoneNode, targetContainerID, true)

	if !errors.Is(err, ErrEntryNotFound) {
		t.Fatalf("a deleted file must be reported as not found, got %v", err)
	}
	if len(daemon.writes) != 0 {
		t.Errorf("nothing may be set aside or written for a file the generation does not hold: %v", daemon.writes)
	}
}
