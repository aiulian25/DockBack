package store

import (
	"slices"
	"testing"
)

const (
	copiesOnAnotherDestination = `[` + localCopyJSON + `,{"kind":"dest","dest_id":"d2","name":"d2","type":"local"}]`
	destinationUnderTest       = "d1"
	anotherDestination         = "d2"
	startOfADestinationsID     = "d"
	destinationNothingNames    = "d3"
	adoptedCopies              = `[{"kind":"dest","dest_id":"d1","name":"d1","type":"local"}]`
	noCopiesRecorded           = `[]`
	backupFailed               = "failed"
	backupRunning              = "running"
)

func TestTheCopiesNamingADestinationAreFoundWhateverTheirState(t *testing.T) {
	st := testStore(t)
	addNode(t, st, pendingTestNode, "")
	storePending(t, st,
		pendingRow{id: "finished", createdAt: 1, copies: finishedCopies},
		pendingRow{id: "failed", createdAt: 2, copies: failedCopies},
		pendingRow{id: "being-deleted", createdAt: 3, copies: incompleteCopies, status: BackupStatusDeleting},
		pendingRow{id: "local-only", createdAt: 4, copies: localOnlyCopies},
		pendingRow{id: "elsewhere", createdAt: 5, copies: copiesOnAnotherDestination},
	)
	wanted := map[string][]string{
		destinationUnderTest:    {failedCopies, finishedCopies, incompleteCopies},
		anotherDestination:      {copiesOnAnotherDestination},
		startOfADestinationsID:  {},
		destinationNothingNames: {},
	}
	for destinationID, want := range wanted {
		naming, err := st.ListLocationsNaming(destinationID)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(naming)
		slices.Sort(want)
		if !slices.Equal(naming, want) {
			t.Errorf("%s is named by %v, want %v", destinationID, naming, want)
		}
	}
}

// A backup that failed or is still running stored no archive, and one being
// deleted is on its way out, so none of them says what a folder should hold.
func TestTheCopiesOfEveryStoredBackupAreListed(t *testing.T) {
	st := testStore(t)
	addNode(t, st, pendingTestNode, "")
	storePending(t, st,
		pendingRow{id: "stored-here", createdAt: 1, copies: localOnlyCopies},
		pendingRow{id: "sent-on", createdAt: 2, copies: finishedCopies},
		pendingRow{id: "adopted", createdAt: 3, copies: adoptedCopies},
		pendingRow{id: "from-before-copies-were-recorded", createdAt: 4, copies: noCopiesRecorded},
		pendingRow{id: "failed", createdAt: 5, copies: noCopiesRecorded, status: backupFailed},
		pendingRow{id: "running", createdAt: 6, copies: noCopiesRecorded, status: backupRunning},
		pendingRow{id: "being-deleted", createdAt: 7, copies: incompleteCopies, status: BackupStatusDeleting},
	)
	want := []string{localOnlyCopies, finishedCopies, adoptedCopies, noCopiesRecorded}

	stored, err := st.ListLocationsOfStoredBackups()
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(stored)
	slices.Sort(want)
	if !slices.Equal(stored, want) {
		t.Errorf("listed %v, want %v", stored, want)
	}
}
