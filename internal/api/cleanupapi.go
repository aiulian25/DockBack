package api

import (
	"errors"
	"fmt"
	"net/http"

	"dockback/internal/backup"
	"dockback/internal/store"
)

// Unfinished cleanup (DBC-003): hold-journal rows that no running operation owns.
// A container DockBack could not unpause, a hook window it could not close, a
// restore a restart cut short. An alert tells whoever is there; these rows are what
// is still owed, and they stay until it is done or somebody dismisses them.

const (
	auditCleanupRetry   = "cleanup.retry"
	auditCleanupDismiss = "cleanup.dismiss"
	auditCleanupSettled = "settled"

	cleanupGoneMessage = "this cleanup is no longer on record — it was finished or dismissed"
)

// cleanupErrorStatus maps what the engine said about a row to an HTTP status.
func cleanupErrorStatus(err error) int {
	if errors.Is(err, store.ErrNotFound) {
		return http.StatusNotFound
	}
	if errors.Is(err, backup.ErrHoldBusy) {
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

func cleanupErrorMessage(err error) string {
	if errors.Is(err, store.ErrNotFound) {
		return cleanupGoneMessage
	}
	return err.Error()
}

// describeCleanup is a row in one line, for the audit trail.
func describeCleanup(row store.WorkloadHold) string {
	return fmt.Sprintf("%s on node %s, operation %s, after %d attempt(s): %s", row.Kind, row.NodeID, row.OpID, row.Attempts, row.Outcome)
}

// handleListUnfinishedCleanup returns the rows waiting for another attempt or for
// somebody to act.
func (s *Server) handleListUnfinishedCleanup(w http.ResponseWriter, r *http.Request) {
	rows, err := s.engine.UnfinishedCleanup()
	if err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cleanup": rows})
}

// handleRetryCleanup makes one attempt at a row now, because the operator asked.
// Asking is what allows a hook window's own commands to run a second time. The
// attempt runs on the server's context: closing the tab must not abandon an
// unpause half-way.
func (s *Server) handleRetryCleanup(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	asked, err := s.store.GetWorkloadHold(id)
	if err != nil {
		errJSON(w, cleanupErrorStatus(err), cleanupErrorMessage(err))
		return
	}
	if err := s.engine.RetryCleanup(s.rootContext(), id); err != nil {
		errJSON(w, cleanupErrorStatus(err), cleanupErrorMessage(err))
		return
	}
	left, err := s.store.GetWorkloadHold(id)
	if errors.Is(err, store.ErrNotFound) {
		_ = s.store.Audit(userFrom(r), auditCleanupRetry, asked.Name, auditCleanupSettled)
		writeJSON(w, http.StatusOK, map[string]any{"settled": true})
		return
	}
	if err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.store.Audit(userFrom(r), auditCleanupRetry, left.Name, describeCleanup(left))
	writeJSON(w, http.StatusOK, map[string]any{"settled": false, "cleanup": left})
}

// handleDismissCleanup takes a row off the record on the operator's word that it
// needs nothing more. What it was goes to the audit trail.
func (s *Server) handleDismissCleanup(w http.ResponseWriter, r *http.Request) {
	dismissed, err := s.engine.DismissCleanup(r.PathValue("id"))
	if err != nil {
		errJSON(w, cleanupErrorStatus(err), cleanupErrorMessage(err))
		return
	}
	_ = s.store.Audit(userFrom(r), auditCleanupDismiss, dismissed.Name, describeCleanup(dismissed))
	writeJSON(w, http.StatusOK, map[string]string{"status": "dismissed"})
}
