package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"dockback/internal/backup"
	"dockback/internal/notify"
	"dockback/internal/store"
)

// backfillSendTimeout bounds one candidate's send.
const backfillSendTimeout = 6 * time.Hour

// reasonNoBackfillResult stands in for a send that ended without an error and
// without an answer for the destination, which it never should.
const reasonNoBackfillResult = "the send did not report what it did for this destination"

// backfillState is the live progress of a per-destination backfill sweep (F51).
// Every candidate is counted once, under what its send did (DBC-008), so the five
// counters add up to Total when the sweep has finished.
//
// Done and Failed are the fields this answer has always had, and keep their names
// for a client that reads only them. They are now exact: both used to be decided
// by whether the send returned an error, which it does not for a copy that was
// deferred, left incomplete or stopped.
type backfillState struct {
	Total int `json:"total"`
	// Done is the copies this sweep finished on the destination: the archive, and
	// its recovery envelope beside it. It is the "mirrored" number and nothing else
	// is counted in it.
	Done int `json:"done"`
	// Failed is the sends that were tried and did not finish.
	Failed int `json:"failed"`
	// Deferred is the copies put off that go without anyone asking: when the upload
	// window opens, or when the generation under them has arrived.
	Deferred int `json:"deferred"`
	// AlreadyHealthy is the backups that had a sound copy there by the time their
	// turn came, so nothing was sent.
	AlreadyHealthy int `json:"already_healthy"`
	// Refused is the copies that were not sent and will not be until someone acts.
	Refused   int   `json:"refused"`
	Running   bool  `json:"running"`
	StartedAt int64 `json:"started_at,omitempty"`
}

// count adds one candidate under what its send did.
func (st *backfillState) count(outcome backup.SendOutcome) {
	switch outcome {
	case backup.SendPublished:
		st.Done++
	case backup.SendAlreadyHealthy:
		st.AlreadyHealthy++
	case backup.SendDeferred:
		st.Deferred++
	case backup.SendRefused:
		st.Refused++
	default:
		st.Failed++
	}
}

// needsSomeone reports whether the sweep left a copy that did not arrive and is
// not simply waiting its turn.
func (st backfillState) needsSomeone() bool { return st.Failed+st.Refused > 0 }

// summary says what the sweep did in words: always how many copies were mirrored,
// then each other outcome that happened.
func (st backfillState) summary() string {
	parts := []string{fmt.Sprintf("%d mirrored", st.Done)}
	others := []struct {
		count int
		label string
	}{
		{st.AlreadyHealthy, "already there"},
		{st.Deferred, "deferred"},
		{st.Refused, "not sent"},
		{st.Failed, "failed"},
	}
	for _, other := range others {
		if other.count > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", other.count, other.label))
		}
	}
	return fmt.Sprintf("%s of %d", strings.Join(parts, ", "), st.Total)
}

// auditDetail is the finished sweep's counters for the audit trail. done, failed
// and total keep the names and the order they had before the others were added.
func (st backfillState) auditDetail() string {
	return fmt.Sprintf("done=%d failed=%d deferred=%d already_healthy=%d refused=%d total=%d",
		st.Done, st.Failed, st.Deferred, st.AlreadyHealthy, st.Refused, st.Total)
}

// backfillResult is what one candidate's send did for the destination being
// backfilled. A send that ended before it looked at any destination answers for
// none: another send holding the backup is a copy not sent, and anything else is a
// failure.
func backfillResult(destID string, results []backup.SendResult, sendErr error) backup.SendResult {
	for _, result := range results {
		if result.DestID == destID {
			return result
		}
	}
	unanswered := backup.SendResult{DestID: destID, Outcome: backup.SendFailed, Detail: reasonNoBackfillResult}
	if sendErr == nil {
		return unanswered
	}
	unanswered.Detail = sendErr.Error()
	if errors.Is(sendErr, backup.ErrMirrorBusy) {
		unanswered.Outcome = backup.SendRefused
	}
	return unanswered
}

// backfillLine is one candidate's line in the queue log, and the level it is
// logged at.
func backfillLine(targetName, destName string, result backup.SendResult) (level, line string) {
	sentTo := fmt.Sprintf("Backfill: %s → %q", targetName, destName)
	switch result.Outcome {
	case backup.SendPublished:
		return "INFO", sentTo + " done"
	case backup.SendAlreadyHealthy:
		return "INFO", sentTo + " already has a sound copy, nothing sent"
	case backup.SendDeferred:
		return "INFO", sentTo + " deferred: " + result.Detail
	case backup.SendRefused:
		return "WARN", sentTo + " not sent: " + result.Detail
	}
	return "ERR", sentTo + " failed: " + result.Detail
}

// hasHealthyDestCopy reports whether a backup already holds a GOOD copy on destID,
// by the one test the engine uses (backup.Location.Healthy): finished, and not
// failed by its last check. A "failed"/"deferred"/"incomplete" copy is NOT healthy,
// and neither is one a scrub found fault with (DBC-007), so backfill re-attempts it.
func hasHealthyDestCopy(b *store.Backup, destID string) bool {
	if b.LocationsJSON == "" {
		return false
	}
	var locs []backup.Location
	if json.Unmarshal([]byte(b.LocationsJSON), &locs) != nil {
		return false
	}
	for _, l := range locs {
		if l.DestID == destID && l.Healthy() {
			return true
		}
	}
	return false
}

// backfillCandidates returns the successful backups that should be mirrored to
// destID: those with no healthy copy there AND whose node's effective policy
// includes destID (so a node that excludes this destination is skipped), ordered
// OLDEST-FIRST. Pure — the effective-destinations lookup is injected so it's
// testable without a Server, and it never touches Docker or the network.
// backfillCandidatesFor finds every backup a destination lacks, in the whole
// catalog a page at a time (FIX-022): they are sent oldest first, and the oldest
// are the ones a window of the newest rows left out.
func (s *Server) backfillCandidatesFor(destID string) ([]*store.Backup, error) {
	cands, err := collectFromCatalog(s.store, store.FullBackups, "", func(page []*store.Backup) []*store.Backup {
		return backfillCandidates(page, destID, func(nodeID string) []string { return s.effectivePolicy(nodeID).Destinations })
	})
	sortOldestFirst(cands)
	return cands, err
}

// sortOldestFirst orders backups by age, oldest first, keeping the order of
// those created in the same second.
func sortOldestFirst(backups []*store.Backup) {
	sort.SliceStable(backups, func(i, j int) bool { return backups[i].CreatedAt < backups[j].CreatedAt })
}

func backfillCandidates(all []*store.Backup, destID string, effectiveDests func(nodeID string) []string) []*store.Backup {
	includes := map[string]bool{} // nodeID -> policy includes destID (memoized)
	includesDest := func(nodeID string) bool {
		if v, ok := includes[nodeID]; ok {
			return v
		}
		v := false
		for _, d := range effectiveDests(nodeID) {
			if d == destID {
				v = true
				break
			}
		}
		includes[nodeID] = v
		return v
	}

	var out []*store.Backup
	for _, b := range all {
		if b.Status != "success" {
			continue
		}
		if !includesDest(b.NodeID) {
			continue
		}
		if hasHealthyDestCopy(b, destID) {
			continue
		}
		out = append(out, b)
	}
	sortOldestFirst(out)
	return out
}

// backfillStart marks a destination's backfill running (F51). Returns false when one
// is already running for it (the caller answers 409), so only one runs at a time.
func (s *Server) backfillStart(destID string, total int) bool {
	s.backfillMu.Lock()
	defer s.backfillMu.Unlock()
	if s.backfills == nil {
		s.backfills = map[string]*backfillState{}
	}
	if st := s.backfills[destID]; st != nil && st.Running {
		return false
	}
	s.backfills[destID] = &backfillState{Total: total, Running: true, StartedAt: time.Now().Unix()}
	return true
}

func (s *Server) backfillCount(destID string, outcome backup.SendOutcome) {
	s.backfillMu.Lock()
	defer s.backfillMu.Unlock()
	if st := s.backfills[destID]; st != nil {
		st.count(outcome)
	}
}

func (s *Server) backfillFinish(destID string) {
	s.backfillMu.Lock()
	defer s.backfillMu.Unlock()
	if st := s.backfills[destID]; st != nil {
		st.Running = false
	}
}

// backfillGet returns a snapshot of a destination's backfill progress (zero value
// when it has never run).
func (s *Server) backfillGet(destID string) backfillState {
	s.backfillMu.Lock()
	defer s.backfillMu.Unlock()
	if st := s.backfills[destID]; st != nil {
		return *st
	}
	return backfillState{}
}

// handleBackfillDestination starts a background sweep that mirrors every existing
// backup missing a healthy copy on this destination, oldest-first, ONE upload at a
// time through the single-backup MirrorExisting path (F51). It honors the destination's
// upload window and throttle (F14): outside the window a copy is left deferred, and
// the offsite drain sends it when the window opens.
func (s *Server) handleBackfillDestination(w http.ResponseWriter, r *http.Request) {
	destID := r.PathValue("id")
	d, err := s.store.GetDestination(destID)
	if err != nil {
		errJSON(w, http.StatusNotFound, "destination not found")
		return
	}
	cands, err := s.backfillCandidatesFor(destID)
	if err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Owned work, admitted before the request is answered (DBC-009): shutdown
	// stops the sweep and waits for it, and no sweep starts once it has begun.
	endOp, admitted := s.admitWork()
	if !admitted {
		errJSON(w, http.StatusServiceUnavailable, stoppingMessage)
		return
	}
	if !s.backfillStart(destID, len(cands)) {
		endOp()
		errJSON(w, http.StatusConflict, "a backfill for this destination is already running")
		return
	}
	_ = s.store.Audit(userFrom(r), "destination.backfill", d.Name, fmt.Sprintf("candidates=%d", len(cands)))

	go func() {
		defer endOp()
		defer s.backfillFinish(destID)
		defer guardPanic("backfill", destID, func() { s.logSink("queue", "ERR", "Backfill aborted: internal error (panic)") })
		s.runBackfill(s.rootContext(), d, cands)
	}()

	writeJSON(w, http.StatusAccepted, map[string]any{"status": "started", "candidates": len(cands)})
}

// runBackfill sends each candidate to the destination, one at a time, and counts
// what each send did. What it says at the end, to the log, the alert and the audit
// trail, is those counts.
//
// It stops when root ends, which is DockBack stopping (DBC-009). The send that was
// cut short and the backups not reached are counted as nothing: they are not
// failures, and the next backfill finds them without a healthy copy as this one did.
func (s *Server) runBackfill(root context.Context, d *store.Destination, cands []*store.Backup) {
	s.logSink("queue", "INFO", fmt.Sprintf("Backfill of %q started — %d backup(s) with no healthy copy there", d.Name, len(cands)))
	for _, b := range cands {
		ctx, cancel := context.WithTimeout(root, backfillSendTimeout)
		results, sendErr := s.engine.MirrorExisting(ctx, b.ID, []string{d.ID}, false)
		cancel()
		if root.Err() != nil {
			s.backfillInterrupted(d)
			return
		}
		result := backfillResult(d.ID, results, sendErr)
		s.backfillCount(d.ID, result.Outcome)
		level, line := backfillLine(b.TargetName, d.Name, result)
		s.logSink("queue", level, line)
	}

	st := s.backfillGet(d.ID)
	_ = s.store.Audit("backfill", "destination.backfill.done", d.Name, st.auditDetail())
	if !st.needsSomeone() {
		s.logSink("queue", "INFO", fmt.Sprintf("Backfill of %q finished — %s.", d.Name, st.summary()))
		return
	}
	s.logSink("queue", "WARN", fmt.Sprintf("Backfill of %q finished — %s.", d.Name, st.summary()))
	s.notify(notify.KindNoOffsite, "Backfill finished: "+d.Name,
		fmt.Sprintf("Backfilled %q — %s. Each backup's own page says why its copy failed or was not sent. Run the backfill again once that is put right.", d.Name, st.summary()))
}

// backfillInterrupted records a sweep that DockBack stopping cut short, under its
// own audit action so it is never read as a finished one.
func (s *Server) backfillInterrupted(d *store.Destination) {
	st := s.backfillGet(d.ID)
	_ = s.store.Audit("backfill", "destination.backfill.interrupted", d.Name, st.auditDetail())
	s.logSink("queue", "WARN", fmt.Sprintf("Backfill of %q interrupted by DockBack stopping — %s. Run it again after the restart for the rest.", d.Name, st.summary()))
}

// handleBackfillStatus reports a destination's backfill progress (F51).
func (s *Server) handleBackfillStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.backfillGet(r.PathValue("id")))
}
