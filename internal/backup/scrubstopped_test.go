package backup

import (
	"context"
	"testing"
	"time"
)

// DBC-009: a scrub runs on a context that ends when DockBack stops. What a read
// that was stopped could not open says nothing about the copy, so it is neither
// recorded nor reported.
func TestAScrubThatWasStoppedRecordsNothingAboutTheCopy(t *testing.T) {
	e, st := replicaFixture(t, localCopy())
	var alerts []string
	e.Notify = func(kind, title, _ string) { alerts = append(alerts, kind+": "+title) }
	stopped, stop := context.WithCancel(context.Background())
	stop()

	e.Scrub(stopped, catalogRow(t, st), sourceLocal)

	if read := recordedLocalCopy(t, e, st); read.VerifiedAt != 0 || read.VerifyOK != nil {
		t.Errorf("a read that was stopped left a verdict on the copy: %+v", read)
	}
	if saved := catalogRow(t, st); saved.LastVerifiedAt != 0 {
		t.Errorf("a read that was stopped moved the backup's last-verified clock: %d", saved.LastVerifiedAt)
	}
	if len(alerts) != 0 {
		t.Errorf("a read that was stopped is not a failed scrub: %q", alerts)
	}
}

// A read that ran out of time is recorded as it always was: only a stop is no
// finding.
func TestAScrubThatRanOutOfTimeIsStillRecorded(t *testing.T) {
	e, st := replicaFixture(t, localCopy())
	outOfTime, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	e.Scrub(outOfTime, catalogRow(t, st), sourceLocal)

	if read := recordedLocalCopy(t, e, st); read.VerifiedAt == 0 || read.VerifyOK == nil {
		t.Errorf("the scrub's result was not recorded: %+v", read)
	}
}
