package api

import (
	"errors"
	"fmt"
	"log"
	"net/http"

	"dockback/internal/notify"
	"dockback/internal/store"
)

// What a restored application backup brought with it is held for review
// (CAT-B): the backups that were queued when it was taken do not start, and
// the containers it recorded as paused or stopped are not released, until
// somebody asks. An ordinary restart finds nothing to hold.

const (
	auditHeldBackupRun            = "backup.held.run"
	auditHeldBackupDismissed      = "backup.held.dismiss"
	importedOperationsTitle       = "Restored application backup: old queued work is held for review"
	importedOperationsText        = "The application backup that was restored held %d queued backup(s) and %d record(s) of containers it had paused or stopped at the time. They may be out of date, so none was started or released. Review them: start or dismiss each held backup on the Backups page, and retry or dismiss each record under Unfinished cleanup on the Logs page."
	importedOperationsUnheldTitle = "Restored application backup: old queued work could not be set aside"
	importedOperationsUnheldText  = "The queued backups and hold records that came with the restored application backup could not be marked for review (%v). Until DockBack is restarted and that works, queued backups are not resumed and unfinished cleanup is not retried, so that nothing old is replayed. New backups and schedules run as usual."
	heldBackupNotFound            = "no held backup with that id"
	heldBackupUnreadable          = "that held backup's options cannot be read, so it was removed without running"
)

// holdImportedOperations runs once at start, before the queue is resumed and
// before the journal is settled.
func (s *Server) holdImportedOperations() {
	held, err := s.store.HoldImportedOperations()
	if err != nil {
		// Nothing was held, and the marker is still there for the next start. The
		// queue and the journal are left alone by this one rather than replayed.
		log.Printf("startup: the restored queue and hold records could not be held for review: %v", err)
		s.importedOperationsUnsettled = true
		s.notify(notify.KindBackupFailed, importedOperationsUnheldTitle, fmt.Sprintf(importedOperationsUnheldText, err))
		return
	}
	if !held.Any() {
		return
	}
	log.Printf("startup: held %d queued backup(s) and %d hold record(s) that came with a restored application backup", held.QueuedJobs, held.Holds)
	s.notify(notify.KindBackupFailed, importedOperationsTitle, fmt.Sprintf(importedOperationsText, held.QueuedJobs, held.Holds))
}

// settleHoldsOfTheLastProcess and resumeQueueOfTheLastProcess are the two
// things a start replays. Neither happens while a restored catalog's queue and
// journal are still unheld.
func (s *Server) settleHoldsOfTheLastProcess() {
	if s.importedOperationsUnsettled {
		return
	}
	s.reconcileHolds()
}

func (s *Server) resumeQueueOfTheLastProcess() {
	if s.importedOperationsUnsettled {
		return
	}
	s.resumeQueuedJobs()
}

// heldBackups lists the queued backups that wait for somebody, oldest first.
func (s *Server) heldBackups() []WaitingBackup {
	held := []WaitingBackup{}
	rows, err := s.store.ListHeldQueuedJobs()
	if err != nil {
		log.Printf("queue: the held backups could not be read: %v", err)
		return held
	}
	if len(rows) == 0 {
		return held
	}
	scheduleNames := s.scheduleNamesByID()
	for _, row := range rows {
		held = append(held, s.heldBackup(row, scheduleNames))
	}
	return held
}

func (s *Server) heldBackup(row *store.QueuedJobRow, scheduleNames map[string]string) WaitingBackup {
	shown := WaitingBackup{
		ID: row.ID, NodeID: row.NodeID, NodeName: row.NodeName, Target: row.ID,
		ScheduleID: row.ScheduleID, ScheduleName: scheduleNames[row.ScheduleID],
		QueuedAt: row.QueuedAt, NotBefore: row.NotBefore, Attempt: firstAttempt,
	}
	job, readable := s.queuedJobFromRow(row)
	if !readable {
		return shown
	}
	shown.Target = s.waitingTargetName(job)
	shown.Attempt = job.opts.Attempt + firstAttempt
	return shown
}

// handleRunHeldBackup starts a held backup on the operator's word: from then
// on it is a queued backup like any other.
func (s *Server) handleRunHeldBackup(w http.ResponseWriter, r *http.Request) {
	row, err := s.store.ReleaseHeldQueuedJob(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		errJSON(w, http.StatusNotFound, heldBackupNotFound)
		return
	}
	if err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !s.requeue(row) {
		errJSON(w, http.StatusConflict, heldBackupUnreadable)
		return
	}
	s.signalQueue()
	_ = s.store.Audit(userFrom(r), auditHeldBackupRun, row.ID, s.waitingBackupNamed(row.ID))
	writeJSON(w, http.StatusOK, map[string]string{"status": "queued"})
}

// handleDismissHeldBackup removes a held backup without running it.
func (s *Server) handleDismissHeldBackup(w http.ResponseWriter, r *http.Request) {
	row, err := s.store.DismissHeldQueuedJob(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		errJSON(w, http.StatusNotFound, heldBackupNotFound)
		return
	}
	if err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.store.Audit(userFrom(r), auditHeldBackupDismissed, row.ID, row.NodeName)
	writeJSON(w, http.StatusOK, map[string]string{"status": "dismissed"})
}
