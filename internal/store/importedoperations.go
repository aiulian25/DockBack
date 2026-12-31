package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// What a restored application backup brings with it besides the catalog: the
// backups that were queued when it was taken and the journal of containers it
// was holding paused or stopped. Both were true of that moment. Since then the
// queued backup has run or been cancelled and the hold been released, and a
// container somebody paused later would match the old journal row. So neither
// is acted on without somebody asking: the queued jobs are held, and the
// journal rows wait for an operator.

const (
	// importedOperationsSetting marks a catalog that has just been put in place
	// by a restore and whose queue and journal have not been held yet. Its value
	// is when it was put in place, in unix seconds.
	importedOperationsSetting = "restore.operations_imported"
	// ImportedHoldOutcome is what a journal row says once it is held.
	ImportedHoldOutcome = "this record came with a restored application backup and may be out of date: check the container before asking for it to be released"

	queuedJobMayStart = 0
	queuedJobHeld     = 1
)

// ImportedOperations counts what a restored catalog brought that is now held.
type ImportedOperations struct {
	QueuedJobs int
	Holds      int
}

// Any reports whether anything was held.
func (imported ImportedOperations) Any() bool {
	return imported.QueuedJobs > 0 || imported.Holds > 0
}

// markOperationsImported writes the marker into a catalog file that is about
// to become the live one. It is written before the swap, so a catalog that
// cannot take it is never put in place.
func markOperationsImported(path string) error {
	catalog, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer catalog.Close()
	_, err = catalog.Exec(`INSERT INTO settings(key, value) VALUES(?, ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		importedOperationsSetting, strconv.FormatInt(time.Now().Unix(), 10))
	return err
}

// HoldImportedOperations holds the queued jobs and the journal rows of a
// catalog a restore has just put in place, and takes the marker away, in one
// transaction. On any other start it finds no marker and changes nothing, so
// an ordinary restart resumes its queue and settles its holds as before.
func (s *Store) HoldImportedOperations() (ImportedOperations, error) {
	var held ImportedOperations
	tx, err := s.db.Begin()
	if err != nil {
		return held, err
	}
	defer func() { _ = tx.Rollback() }()
	var markedAt string
	err = tx.QueryRow(`SELECT value FROM settings WHERE key=?`, importedOperationsSetting).Scan(&markedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return held, nil
	}
	if err != nil {
		return held, err
	}
	jobs, err := tx.Exec(`UPDATE queued_jobs SET held=? WHERE held=?`, queuedJobHeld, queuedJobMayStart)
	if err != nil {
		return held, fmt.Errorf("holding the restored queue: %w", err)
	}
	holds, err := tx.Exec(`UPDATE workload_holds SET needs_operator=1, outcome=?, next_attempt_at=0`, ImportedHoldOutcome)
	if err != nil {
		return held, fmt.Errorf("holding the restored journal: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM settings WHERE key=?`, importedOperationsSetting); err != nil {
		return held, err
	}
	if err := tx.Commit(); err != nil {
		return held, err
	}
	heldJobs, _ := jobs.RowsAffected()
	heldRows, _ := holds.RowsAffected()
	return ImportedOperations{QueuedJobs: int(heldJobs), Holds: int(heldRows)}, nil
}

// ListHeldQueuedJobs returns the queued jobs that wait for somebody to start
// or dismiss them, oldest first.
func (s *Store) ListHeldQueuedJobs() ([]*QueuedJobRow, error) {
	return s.queuedJobs(queuedJobHeld)
}

// ReleaseHeldQueuedJob lets a held job start: it returns the row, which is a
// queued job like any other from then on. ErrNotFound when no held job has
// that id, which is also the answer to a second request for the same one.
func (s *Store) ReleaseHeldQueuedJob(id string) (*QueuedJobRow, error) {
	return s.takeHeldQueuedJob(id, `UPDATE queued_jobs SET held=? WHERE id=? AND held=?`, queuedJobMayStart, id, queuedJobHeld)
}

// DismissHeldQueuedJob removes a held job without running it, and returns what
// it was. ErrNotFound when no held job has that id: a job that may start is
// cancelled as a waiting backup, not dismissed here.
func (s *Store) DismissHeldQueuedJob(id string) (*QueuedJobRow, error) {
	return s.takeHeldQueuedJob(id, `DELETE FROM queued_jobs WHERE id=? AND held=?`, id, queuedJobHeld)
}

// takeHeldQueuedJob reads a held job and applies one change to it in the same
// transaction, so two requests for one job cannot both take it.
func (s *Store) takeHeldQueuedJob(id, change string, arguments ...any) (*QueuedJobRow, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	job := &QueuedJobRow{}
	err = tx.QueryRow(`SELECT id, node_id, node_name, opts_json, priority, seq, not_before, schedule_id, created_at
		FROM queued_jobs WHERE id=? AND held=?`, id, queuedJobHeld).
		Scan(&job.ID, &job.NodeID, &job.NodeName, &job.OptsJSON, &job.Priority, &job.Seq, &job.NotBefore, &job.ScheduleID, &job.QueuedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(change, arguments...); err != nil {
		return nil, err
	}
	return job, tx.Commit()
}
