package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"dockback/internal/store"
)

// DBC-008: a send answers for each destination it was asked about, and the answer
// is what the copy on record says. The counters built on it are covered through
// the backfill handler in internal/api.

const (
	sendArchiveKey = "node1/web/2026-01-01_00-00-00_send.dback"
	sendBackupID   = "bk-send"
)

// onlyResult fails unless a send answered for exactly one destination.
func onlyResult(t *testing.T, results []SendResult) SendResult {
	t.Helper()
	if len(results) != 1 {
		t.Fatalf("want one result, got %+v", results)
	}
	return results[0]
}

func outcomes(results []SendResult) map[string]SendOutcome {
	byDestination := map[string]SendOutcome{}
	for _, result := range results {
		byDestination[result.DestID] = result.Outcome
	}
	return byDestination
}

func TestACopysRecordSaysWhatItsSendDid(t *testing.T) {
	cases := []struct {
		name string
		copy Location
		want SendOutcome
	}{
		{"finished", destCopy(func(*Location) {}), SendPublished},
		{"finished and since verified", destCopy(func(l *Location) { l.VerifyOK = checked(true) }), SendPublished},
		{"failed its check and was not replaced", destCopy(func(l *Location) { l.VerifyOK = checked(false) }), SendRefused},
		{"put off for its window", destCopy(func(l *Location) { l.Status = "deferred" }), SendDeferred},
		{"held back by a generation on its way", destCopy(func(l *Location) { l.Status, l.Blocked = "deferred", BlockedParentWaiting }), SendDeferred},
		{"held back by a generation that is gone", destCopy(func(l *Location) { l.Status, l.Blocked = "deferred", BlockedParentMissing }), SendRefused},
		{"incomplete, held back by a generation on its way", destCopy(func(l *Location) { l.Status, l.Blocked = LocationIncomplete, BlockedParentWaiting }), SendDeferred},
		{"incomplete, held back by a damaged generation", destCopy(func(l *Location) { l.Status, l.Blocked = LocationIncomplete, BlockedParentDamaged }), SendRefused},
		{"archive there, envelope not", destCopy(func(l *Location) { l.Status = LocationIncomplete }), SendFailed},
		{"upload failed", destCopy(func(l *Location) { l.Status = "failed" }), SendFailed},
		{"given up on", destCopy(func(l *Location) { l.Status, l.GaveUp = "failed", true }), SendRefused},
		{"incomplete and given up on", destCopy(func(l *Location) { l.Status, l.GaveUp = LocationIncomplete, true }), SendRefused},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := outcomeOfCopy(c.copy); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestASendIsPlannedPerDestination(t *testing.T) {
	destinations := []*store.Destination{
		{ID: "sound", Name: "sound", Enabled: true},
		{ID: "empty", Name: "empty", Enabled: true},
		{ID: "off", Name: "off", Enabled: false},
	}
	healthy := map[string]bool{"sound": true}

	t.Run("every enabled destination", func(t *testing.T) {
		plan := planSend(destinations, nil, healthy)

		if !slices.Equal(plan.selected, []string{"empty"}) {
			t.Fatalf("only the destination without a sound copy is sent to: %v", plan.selected)
		}
		want := map[string]SendOutcome{"sound": SendAlreadyHealthy}
		if got := outcomes(plan.settled); len(got) != len(want) || got["sound"] != want["sound"] {
			t.Fatalf("a disabled destination is not part of a send to all of them: %+v", plan.settled)
		}
	})

	t.Run("the destinations named", func(t *testing.T) {
		plan := planSend(destinations, []string{"sound", "empty", "off", "deleted"}, healthy)

		if !slices.Equal(plan.selected, []string{"empty"}) {
			t.Fatalf("selected %v", plan.selected)
		}
		got := outcomes(plan.settled)
		want := map[string]SendOutcome{"sound": SendAlreadyHealthy, "off": SendRefused, "deleted": SendRefused}
		if len(got) != len(want) {
			t.Fatalf("each destination named gets an answer: %+v", plan.settled)
		}
		for destID, outcome := range want {
			if got[destID] != outcome {
				t.Errorf("%s: got %q, want %q", destID, got[destID], outcome)
			}
		}
	})
}

func sendFixture(t *testing.T) (*Engine, *store.Store, []byte) {
	t.Helper()
	e, st, key, _ := lockTestEngine(t)
	fastMirrorRetries(t)
	addGeneration(t, e, st, drainGeneration{id: sendBackupID, archiveKey: sendArchiveKey, locations: []Location{localOnly()}})
	return e, st, key
}

func TestASendAnswersForEveryDestinationItWasAskedAbout(t *testing.T) {
	e, st, key := sendFixture(t)
	soundDir, emptyDir := t.TempDir(), t.TempDir()
	sealDest(t, st, key, "sound", soundDir, "false")
	sealDest(t, st, key, "empty", emptyDir, "false")
	recordCopies(t, st, sendBackupID, healthyOn("sound"))

	results, err := e.MirrorExisting(context.Background(), sendBackupID, nil, true)

	if err != nil {
		t.Fatal(err)
	}
	got := outcomes(results)
	if len(results) != 2 || got["sound"] != SendAlreadyHealthy || got["empty"] != SendPublished {
		t.Fatalf("got %+v", results)
	}
	if onDisk(soundDir, sendArchiveKey) || !onDisk(emptyDir, sendArchiveKey) {
		t.Error("only the destination without a copy is sent to")
	}
}

// "Nothing to mirror" used to be the whole answer, and was the same for a copy that
// was already sound as for a destination nothing can be sent to.
func TestASendWithNothingToDoSaysWhyForEachDestination(t *testing.T) {
	e, st, key := sendFixture(t)
	sealDest(t, st, key, "sound", t.TempDir(), "false")
	sealDest(t, st, key, "off", t.TempDir(), "false")
	off, err := st.GetDestination("off")
	if err != nil {
		t.Fatal(err)
	}
	off.Enabled = false
	if err := st.UpdateDestination(off); err != nil {
		t.Fatal(err)
	}
	recordCopies(t, st, sendBackupID, healthyOn("sound"))

	results, err := e.MirrorExisting(context.Background(), sendBackupID, []string{"sound", "off", "deleted"}, true)

	if !errors.Is(err, ErrNothingToMirror) {
		t.Fatalf("the error callers already handle stays: %v", err)
	}
	got := outcomes(results)
	if len(results) != 3 || got["sound"] != SendAlreadyHealthy || got["off"] != SendRefused || got["deleted"] != SendRefused {
		t.Fatalf("got %+v", results)
	}
}

func TestASendOutsideTheWindowIsDeferredAndSaysUntilWhen(t *testing.T) {
	e, st, key := sendFixture(t)
	dir := t.TempDir()
	start, end := closedWindow()
	windowDest(t, st, key, "d1", dir, start, end)

	results, err := e.MirrorExisting(context.Background(), sendBackupID, []string{"d1"}, false)

	if err != nil {
		t.Fatal(err)
	}
	result := onlyResult(t, results)
	if result.Outcome != SendDeferred || !strings.Contains(result.Detail, "outside upload window") || result.Name != "d1" {
		t.Fatalf("got %+v", result)
	}
	if onDisk(dir, sendArchiveKey) {
		t.Error("a deferred copy is not sent")
	}
}

func TestAnUploadThatFailsIsAFailedCopyNotAnError(t *testing.T) {
	e, st, key := sendFixture(t)
	dir := t.TempDir()
	sealDest(t, st, key, "d1", dir, "false")
	if err := os.MkdirAll(filepath.Join(dir, sendArchiveKey), 0o750); err != nil {
		t.Fatal(err)
	}

	results, err := e.MirrorExisting(context.Background(), sendBackupID, []string{"d1"}, true)

	if err != nil {
		t.Fatalf("a copy that did not arrive is a result, not an error of the send: %v", err)
	}
	result := onlyResult(t, results)
	if result.Outcome != SendFailed || result.Detail == "" {
		t.Fatalf("got %+v", result)
	}
	if l := copyOn(t, e, st, sendBackupID, "d1"); l.Status != "failed" || l.Detail != result.Detail {
		t.Fatalf("the result is what the copy on record says: %+v against %+v", l, result)
	}
}

func TestAnArchiveWithoutItsEnvelopeIsAFailedCopy(t *testing.T) {
	e, st, key := sendFixture(t)
	dir := t.TempDir()
	sealDest(t, st, key, "d1", dir, "false")
	if err := os.MkdirAll(filepath.Join(dir, sendArchiveKey+sidecarManifest), 0o750); err != nil {
		t.Fatal(err)
	}

	results, err := e.MirrorExisting(context.Background(), sendBackupID, []string{"d1"}, true)

	if err != nil {
		t.Fatal(err)
	}
	if result := onlyResult(t, results); result.Outcome != SendFailed || !strings.Contains(result.Detail, "recovery envelope") {
		t.Fatalf("got %+v", result)
	}
	if !onDisk(dir, sendArchiveKey) {
		t.Fatal("the fixture needs the archive to have arrived")
	}
}

// A send stopped before it reached a destination records nothing for it, and used
// to return nil all the same.
func TestASendStoppedPartWayIsNotAFinishedCopy(t *testing.T) {
	e, st, key := sendFixture(t)
	dir := t.TempDir()
	sealDest(t, st, key, "d1", dir, "false")
	stopped, stop := context.WithCancel(context.Background())
	stop()

	results, err := e.MirrorExisting(stopped, sendBackupID, []string{"d1"}, true)

	if err != nil {
		t.Fatal(err)
	}
	if result := onlyResult(t, results); result.Outcome != SendFailed || result.Detail != reasonSendStopped || result.Name != "d1" {
		t.Fatalf("got %+v", result)
	}
	if onDisk(dir, sendArchiveKey) {
		t.Error("nothing was sent")
	}
}

func TestASendWithoutItsSourceRefusesTheDestinationsThatNeedIt(t *testing.T) {
	e, st, key := sendFixture(t)
	sealDest(t, st, key, "d1", t.TempDir(), "false")
	if err := e.Storage.Delete(context.Background(), sendArchiveKey); err != nil {
		t.Fatal(err)
	}

	results, err := e.MirrorExisting(context.Background(), sendBackupID, []string{"d1"}, true)

	if !errors.Is(err, ErrMirrorSourceGone) {
		t.Fatalf("the error the drain gives up on stays: %v", err)
	}
	if result := onlyResult(t, results); result.Outcome != SendRefused || !strings.Contains(result.Detail, "local archive") {
		t.Fatalf("got %+v", result)
	}
}

// Held back by a generation only a person can put right (DBC-007): recorded as
// deferred, and not something to wait for.
func TestADeltaOnlySomeoneCanUnblockIsRefusedNotDeferred(t *testing.T) {
	e, st, key, _ := lockTestEngine(t)
	sealDest(t, st, key, "d1", t.TempDir(), "false")
	addGeneration(t, e, st, drainGeneration{id: "delta", parent: "gone", archiveKey: drainDeltaKey, createdAt: 2, locations: []Location{localOnly()}})

	results, err := e.MirrorExisting(context.Background(), "delta", []string{"d1"}, true)

	if err != nil {
		t.Fatal(err)
	}
	if result := onlyResult(t, results); result.Outcome != SendRefused || !strings.Contains(result.Detail, "no longer in the catalog") {
		t.Fatalf("got %+v", result)
	}
}

// A send that never looked at a destination has no answer for one.
func TestASendThatCouldNotStartAnswersForNoDestination(t *testing.T) {
	e, st, key := sendFixture(t)
	sealDest(t, st, key, "d1", t.TempDir(), "false")
	e.mirrorClaims.Store(sendBackupID, struct{}{})

	results, err := e.MirrorExisting(context.Background(), sendBackupID, []string{"d1"}, true)

	if !errors.Is(err, ErrMirrorBusy) || results != nil {
		t.Fatalf("got %+v, %v", results, err)
	}
}
