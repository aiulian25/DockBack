package store

// Schedule dispatch outbox (DBC-011).
//
// A schedule's window is accounted for by moving its last_run. What the window
// owes — a backup of each of its targets — used to exist only in the goroutine
// that was about to hand it out, so a process that died or was stopped in between
// left a window that was accounted for and never backed up. Here the owing is in
// the catalog: an occurrence is one window that has fired, and it holds an intent
// for every target that has not been taken on yet.

// ScheduleFiring is one window of a schedule being accounted for.
type ScheduleFiring struct {
	ScheduleID string
	// Baseline is the last_run the decision to fire was made on. The window is
	// accounted for only if the schedule still holds it.
	Baseline    int64
	FiredAt     int64  // the schedule's new last_run
	NextRun     int64  // informational, as on the schedule's row
	ScheduledAt int64  // the window itself, unix seconds
	PlanJSON    string // the schedule as it stood when the window fired
	Targets     int    // how many targets that plan holds
}

// ScheduleIntent names one target a fired window still owes: its occurrence, and
// the target's place in that occurrence's plan.
type ScheduleIntent struct {
	OccurrenceID int64
	Position     int
}

// ScheduleOccurrence is a window that has fired and still owes targets.
type ScheduleOccurrence struct {
	ID          int64
	ScheduleID  string
	ScheduledAt int64
	FiredAt     int64
	PlanJSON    string
	Owed        []ScheduleIntent // in plan order
}

// FireSchedule accounts for a window and records what it owes, in one
// transaction: the schedule's last_run moves on from the baseline, and the
// occurrence and an intent for each of its targets are written with it. fired is
// false, and nothing is written, when the schedule no longer holds the baseline —
// another start has accounted for the window, or the schedule has gone — or is
// no longer the plan the decision was made on: switched off, or saved with other
// targets or another time since the tick read it (FIX-024). The tick reads it
// again next time and decides on what is saved then.
func (s *Store) FireSchedule(firing ScheduleFiring) (fired bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	moved, err := tx.Exec(`UPDATE schedules SET last_run=?, next_run=?
		WHERE id=? AND last_run=? AND enabled=1 AND options_json=?`,
		firing.FiredAt, firing.NextRun, firing.ScheduleID, firing.Baseline, firing.PlanJSON)
	if err != nil {
		return false, err
	}
	if holders, err := moved.RowsAffected(); err != nil || holders == 0 {
		return false, err
	}
	occurrence, err := tx.Exec(`INSERT INTO schedule_occurrences(schedule_id, scheduled_at, fired_at, plan_json)
		VALUES(?,?,?,?)`, firing.ScheduleID, firing.ScheduledAt, firing.FiredAt, firing.PlanJSON)
	if err != nil {
		return false, err
	}
	occurrenceID, err := occurrence.LastInsertId()
	if err != nil {
		return false, err
	}
	for position := range firing.Targets {
		if _, err := tx.Exec(`INSERT INTO schedule_intents(occurrence_id, position) VALUES(?,?)`, occurrenceID, position); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// BaselineSchedule gives a schedule that has never been evaluated its starting
// point, so that it fires at its next time and not at once. Only the two timing
// columns are written, and only on the schedule the tick read: one that has been
// deleted since is not brought back, and one that has been switched off or
// changed is left for the next tick (FIX-024). set is false when nothing was
// written.
func (s *Store) BaselineSchedule(read *Schedule, lastRun, nextRun int64) (set bool, err error) {
	written, err := s.db.Exec(`UPDATE schedules SET last_run=?, next_run=?
		WHERE id=? AND last_run=0 AND enabled=? AND options_json=?`,
		lastRun, nextRun, read.ID, enabledColumn(read.Enabled), read.OptionsJSON)
	if err != nil {
		return false, err
	}
	rows, err := written.RowsAffected()
	return rows == 1, err
}

// OwedScheduleOccurrences returns every fired window that still owes a target,
// oldest first, each with what it owes.
func (s *Store) OwedScheduleOccurrences() ([]*ScheduleOccurrence, error) {
	rows, err := s.db.Query(`SELECT o.id, o.schedule_id, o.scheduled_at, o.fired_at, o.plan_json, i.position
		FROM schedule_occurrences o JOIN schedule_intents i ON i.occurrence_id=o.id
		ORDER BY o.id, i.position`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	owing := []*ScheduleOccurrence{}
	for rows.Next() {
		read := ScheduleOccurrence{}
		position := 0
		if err := rows.Scan(&read.ID, &read.ScheduleID, &read.ScheduledAt, &read.FiredAt, &read.PlanJSON, &position); err != nil {
			return nil, err
		}
		if len(owing) == 0 || owing[len(owing)-1].ID != read.ID {
			owing = append(owing, &read)
		}
		occurrence := owing[len(owing)-1]
		occurrence.Owed = append(occurrence.Owed, ScheduleIntent{OccurrenceID: read.ID, Position: position})
	}
	return owing, rows.Err()
}

// SettleScheduleIntent takes a target off what its window owes and queues the
// backups it came to, in one transaction: a target is never both owed and queued,
// and never neither. jobs is empty for a target that came to nothing, and for one
// whose work ran outside the queue and is over. settled is false, and nothing is
// queued, when the target was not owed any more — another start has taken it on.
func (s *Store) SettleScheduleIntent(intent ScheduleIntent, jobs []QueuedJobRow) (settled bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	taken, err := tx.Exec(`DELETE FROM schedule_intents WHERE occurrence_id=? AND position=?`, intent.OccurrenceID, intent.Position)
	if err != nil {
		return false, err
	}
	if owed, err := taken.RowsAffected(); err != nil || owed == 0 {
		return false, err
	}
	for _, job := range jobs {
		if err := saveQueuedJob(tx, job); err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec(`DELETE FROM schedule_occurrences WHERE id=?
		AND NOT EXISTS (SELECT 1 FROM schedule_intents WHERE occurrence_id=?)`, intent.OccurrenceID, intent.OccurrenceID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
