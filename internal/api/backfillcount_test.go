package api

import (
	"errors"
	"strings"
	"testing"

	"dockback/internal/backup"
)

// DBC-008: how one candidate's send becomes one count and one log line. Pure; the
// sweep itself is run through the handler in backfill_test.go.

func TestEveryCandidateIsCountedOnceUnderWhatItsSendDid(t *testing.T) {
	sends := []backup.SendOutcome{
		backup.SendPublished, backup.SendPublished, backup.SendAlreadyHealthy,
		backup.SendDeferred, backup.SendRefused, backup.SendFailed,
		// An outcome this build does not know is not a copy that arrived.
		backup.SendOutcome("something newer"),
	}
	state := backfillState{Total: len(sends)}

	for _, outcome := range sends {
		state.count(outcome)
	}

	want := backfillState{Total: 7, Done: 2, AlreadyHealthy: 1, Deferred: 1, Refused: 1, Failed: 2}
	if state != want {
		t.Fatalf("got %+v, want %+v", state, want)
	}
	if counted := state.Done + state.AlreadyHealthy + state.Deferred + state.Refused + state.Failed; counted != state.Total {
		t.Fatalf("the counters must add up to the total: %d of %d", counted, state.Total)
	}
}

func TestOnlyACopyThatFailedOrWasNotSentNeedsSomeone(t *testing.T) {
	quiet := backfillState{Total: 4, Done: 2, AlreadyHealthy: 1, Deferred: 1}
	if quiet.needsSomeone() {
		t.Errorf("mirrored, already there and deferred need nobody: %+v", quiet)
	}
	for _, state := range []backfillState{{Total: 1, Failed: 1}, {Total: 1, Refused: 1}} {
		if !state.needsSomeone() {
			t.Errorf("must be reported: %+v", state)
		}
	}
}

func TestASendsAnswerForTheDestinationIsTheCandidatesResult(t *testing.T) {
	const destID = "d1"
	other := backup.SendResult{DestID: "d2", Outcome: backup.SendPublished}
	storeDown := errors.New("database is locked")
	cases := []struct {
		name       string
		results    []backup.SendResult
		sendErr    error
		want       backup.SendOutcome
		wantDetail string
	}{
		{name: "the send answered for it", results: []backup.SendResult{other, {DestID: destID, Outcome: backup.SendDeferred, Detail: "outside upload window"}},
			want: backup.SendDeferred, wantDetail: "outside upload window"},
		{name: "already there, which the send also reports as nothing to do", results: []backup.SendResult{{DestID: destID, Outcome: backup.SendAlreadyHealthy}},
			sendErr: backup.ErrNothingToMirror, want: backup.SendAlreadyHealthy},
		{name: "another send holds the backup", sendErr: backup.ErrMirrorBusy, want: backup.SendRefused, wantDetail: backup.ErrMirrorBusy.Error()},
		{name: "the send could not start", sendErr: storeDown, want: backup.SendFailed, wantDetail: storeDown.Error()},
		{name: "the send answered only for another destination", results: []backup.SendResult{other}, want: backup.SendFailed, wantDetail: reasonNoBackfillResult},
		{name: "the send answered nothing at all", want: backup.SendFailed, wantDetail: reasonNoBackfillResult},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := backfillResult(destID, c.results, c.sendErr)

			if got.DestID != destID || got.Outcome != c.want || got.Detail != c.wantDetail {
				t.Fatalf("got %+v, want %q (%q)", got, c.want, c.wantDetail)
			}
		})
	}
}

func TestTheSummaryNamesWhatHappenedAndAlwaysWhatWasMirrored(t *testing.T) {
	cases := map[string]backfillState{
		"3 mirrored of 3":             {Total: 3, Done: 3},
		"0 mirrored, 2 deferred of 2": {Total: 2, Deferred: 2},
		"1 mirrored, 1 already there, 1 deferred, 1 not sent, 1 failed of 5": {Total: 5, Done: 1, AlreadyHealthy: 1, Deferred: 1, Refused: 1, Failed: 1},
	}
	for want, state := range cases {
		if got := state.summary(); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestOnlyAFinishedCopyIsLoggedAsDone(t *testing.T) {
	cases := []struct {
		outcome   backup.SendOutcome
		level     string
		mustSay   string
		neverSays string
	}{
		{backup.SendPublished, "INFO", "done", "failed"},
		{backup.SendAlreadyHealthy, "INFO", "already has a sound copy", "done"},
		{backup.SendDeferred, "INFO", "deferred: the reason", "done"},
		{backup.SendRefused, "WARN", "not sent: the reason", "done"},
		{backup.SendFailed, "ERR", "failed: the reason", "done"},
	}
	for _, c := range cases {
		level, line := backfillLine("web", "offsite", backup.SendResult{DestID: "d1", Outcome: c.outcome, Detail: "the reason"})

		if level != c.level || !strings.Contains(line, c.mustSay) || strings.HasSuffix(line, c.neverSays) {
			t.Errorf("%s: got %s %q", c.outcome, level, line)
		}
	}
}
