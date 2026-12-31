package api

import (
	"dockback/internal/backup"
	"dockback/internal/store"
)

// One definition of what a recorded drill is evidence of (FIX-033). Every
// projection asks it here: the grade, the runbook, the digest, the insights,
// the metrics and the list the pages read. They used to disagree: a pass
// recorded for a backup the drill had nothing to restore from was "untested" to
// the grade and a pass everywhere else.

// testedDrill is d when the drill restored something and so proved, or
// disproved, a restore; nil for no drill and for a pass that restored nothing.
// The record itself is kept: what changes is only what it is counted as.
func testedDrill(d *store.Drill) *store.Drill {
	if d == nil {
		return nil
	}
	if d.OK && d.Detail == backup.LegacyUntestedDrillDetail {
		return nil
	}
	return d
}

// testedDrills is the drills that tested something, and how many did not.
func testedDrills(all []*store.Drill) (tested []*store.Drill, untested int) {
	tested = make([]*store.Drill, 0, len(all))
	for _, d := range all {
		if testedDrill(d) == nil {
			untested++
			continue
		}
		tested = append(tested, d)
	}
	return tested, untested
}

// copyStanding is what one off-machine copy counts for.
type copyStanding int

const (
	// Published in full and not faulted by the last check of its bytes.
	copyGood copyStanding = iota
	// Queued for its upload window: nothing there yet, and nothing wrong.
	copyAwaited
	// The upload failed or is incomplete.
	copyNotSent
	// Published, and the last check of it failed: the bytes are there and are
	// not to be relied on. A copy that replaces it starts unchecked, and good.
	copyFailedCheck
)

const locationDeferred = "deferred"

// standingOf applies the engine's own rule for a good copy (Location.Healthy),
// so a grade cannot call a copy off-machine protection that a send or a
// backfill would refuse to count.
func standingOf(l backup.Location) copyStanding {
	if l.Healthy() {
		return copyGood
	}
	if l.Status == locationDeferred {
		return copyAwaited
	}
	if l.Status == "" {
		return copyFailedCheck
	}
	return copyNotSent
}
