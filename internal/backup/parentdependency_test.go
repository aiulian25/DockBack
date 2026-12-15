package backup

import (
	"testing"

	"dockback/internal/store"
)

// DBC-007: the one test of a copy's health, and what a generation's copy means for
// a delta built on it. These read the new records directly; the behaviour they
// add up to is covered through the drain in offsitedrain_test.go.

const standingDest = "d1"

func checked(passed bool) *bool { return &passed }

func destCopy(change func(*Location)) Location {
	l := Location{Kind: "dest", DestID: standingDest, Name: standingDest, Type: "local"}
	change(&l)
	return l
}

func TestOnlyAFinishedCopyNoCheckFaultedIsHealthy(t *testing.T) {
	cases := []struct {
		name            string
		copy            Location
		healthy, toSwap bool
	}{
		{"finished, not checked yet", destCopy(func(*Location) {}), true, false},
		{"finished, passed its check", destCopy(func(l *Location) { l.VerifyOK = checked(true) }), true, false},
		{"finished, failed its check", destCopy(func(l *Location) { l.VerifyOK = checked(false) }), false, true},
		{"failed", destCopy(func(l *Location) { l.Status = "failed" }), false, false},
		{"deferred", destCopy(func(l *Location) { l.Status = "deferred" }), false, false},
		{"incomplete", destCopy(func(l *Location) { l.Status = LocationIncomplete }), false, false},
		{"incomplete, with an old failed check", destCopy(func(l *Location) { l.Status, l.VerifyOK = LocationIncomplete, checked(false) }), false, false},
		{"the local copy", Location{Kind: "local", Name: "local", Type: "local"}, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.copy.Healthy(); got != c.healthy {
				t.Errorf("Healthy() = %v, want %v", got, c.healthy)
			}
			if got := c.copy.awaitsReplacing(); got != c.toSwap {
				t.Errorf("awaitsReplacing() = %v, want %v", got, c.toSwap)
			}
		})
	}
}

func TestWhatAGenerationsCopyMeansForADeltaBuiltOnIt(t *testing.T) {
	const gaveUpWhy = "the local archive for this backup is missing"
	cases := []struct {
		name      string
		verdict   string
		copies    []Location
		state     string
		cause     string
		sendFirst bool
	}{
		{name: "never sent there", copies: []Location{localOnly()}, state: BlockedParentWaiting, sendFirst: true},
		{name: "sound", copies: healthyOn(standingDest)},
		{name: "failed its check", copies: failedCheckOn(standingDest), state: BlockedParentDamaged},
		{name: "waiting for its window", copies: deferredOn(standingDest), state: BlockedParentWaiting},
		{name: "being retried", copies: []Location{destCopy(func(l *Location) { l.Status, l.Attempts = "failed", 3 })}, state: BlockedParentWaiting},
		{name: "given up on", copies: []Location{destCopy(func(l *Location) { l.Status, l.GaveUp, l.Detail = "failed", true, gaveUpWhy })},
			state: BlockedParentFailed, cause: gaveUpWhy},
		{name: "archive failed verification", verdict: verifiedFailed, copies: deferredOn(standingDest),
			state: BlockedParentFailed, cause: causeSourceFailed},
		{name: "archive failed verification, copy only lacks its envelope", verdict: verifiedFailed,
			copies: []Location{destCopy(func(l *Location) { l.Status = LocationIncomplete })}, state: BlockedParentWaiting},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			generation := linkOf(&store.Backup{ID: "parent", Verified: c.verdict, LocationsJSON: mustJSON(c.copies)})

			got := generationStanding(generation, standingDest)

			if got.state != c.state || got.cause != c.cause || got.unsent != c.sendFirst {
				t.Fatalf("got %+v, want state %q cause %q unsent %v", got, c.state, c.cause, c.sendFirst)
			}
			if got.holdsBack() && got.generation != "parent" {
				t.Errorf("what holds a delta back names the generation: %+v", got)
			}
			if got.blocksSend() != (c.state != "" && !c.sendFirst) {
				t.Errorf("only a generation the send cannot take first stops it: %+v", got)
			}
		})
	}
}

// A copy the drain gives up on is no longer waiting for a generation: its own
// reason replaces that one.
func TestGivingUpOnACopyDropsWhatHeldItBack(t *testing.T) {
	e, st, _, _ := lockTestEngine(t)
	heldBack := destCopy(func(l *Location) {
		l.Status, l.Blocked, l.BlockedBy, l.Detail = "deferred", BlockedParentWaiting, "parent", "waiting"
	})
	addGeneration(t, e, st, drainGeneration{id: "delta", parent: "parent", archiveKey: drainDeltaKey, createdAt: 2, locations: []Location{localOnly(), heldBack}})
	b, err := st.GetBackup("delta")
	if err != nil {
		t.Fatal(err)
	}

	e.giveUpOnCopy(b, standingDest, ErrMirrorSourceGone)

	l := copyOn(t, e, st, "delta", standingDest)
	if !l.GaveUp || l.Blocked != "" || l.BlockedBy != "" || l.Detail != ErrMirrorSourceGone.Error() {
		t.Fatalf("a given-up copy says why it was given up and nothing else: %+v", l)
	}
}
