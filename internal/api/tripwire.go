package api

import (
	"fmt"
	"net/http"

	"dockback/internal/backup"
)

// Ransomware tripwire (F69) — API surface. Detection lives in the engine
// (internal/backup: AnalyzeDelta/SuspectDelta on incremental deltas); this file
// exposes the hold state and the operator's "reviewed — clear it" action.

// tripwireHoldReason returns the human reason of an active retention hold for a
// (node, target), "" when none. A hold that cannot be read is shown as one: the
// engine treats it as a hold, and the page must agree with what pruning does.
func (s *Server) tripwireHoldReason(nodeID, target string) string {
	reason, err := s.engine.RetentionHoldReason(nodeID, target)
	if err != nil {
		return holdUnreadable
	}
	return reason
}

const holdUnreadable = "the hold state could not be read, so retention is held until it can"

// handleClearTripwire clears a container's retention hold and resets the suspect
// flag on its rows — the operator has reviewed the event (F69). Audited.
func (s *Server) handleClearTripwire(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("id")
	var credentials stepUpBody
	if r.ContentLength != 0 {
		if err := readJSON(r, &credentials); err != nil {
			errJSON(w, http.StatusBadRequest, "invalid request")
			return
		}
	}
	// A hold is the one thing a signed-in session cannot delete past (ADV-02).
	if !s.requireFreshAuth(w, r, credentials) {
		return
	}
	name, err := s.resolveContainerName(nodeID, r.PathValue("cid"))
	if err != nil || name == "" {
		errJSON(w, http.StatusBadGateway, "could not resolve container name")
		return
	}
	n, err := s.store.ClearTargetHold(nodeID, name, backup.RetentionHoldKey(nodeID, name))
	if err != nil {
		errJSON(w, http.StatusInternalServerError, "the hold could not be cleared, so it is still in place: "+err.Error())
		return
	}
	_ = s.store.Audit(userFrom(r), "tripwire.clear", name, fmt.Sprintf("retention hold cleared; %d suspect row(s) reset", n))
	s.logSink("security", "INFO", fmt.Sprintf("Tripwire hold cleared for %s — retention resumes (%d suspect row(s) reset)", name, n))
	writeJSON(w, http.StatusOK, map[string]any{"status": "cleared", "rows_cleared": n})
}
