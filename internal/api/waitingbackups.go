package api

import (
	"fmt"
	"log"
	"net/http"
	"slices"
	"sort"
)

// The backups that wait in the queue, for the page that lists them (SO-5). The
// queue itself is jobqueue.go's; this only describes what is in it.

// firstAttempt is the number a reader gives a backup's first try. The queue counts
// the tries a backup has behind it.
const firstAttempt = 1

// waitingBackupNamedAs is how the audit trail names a backup that was cancelled
// while it waited: its target, then its node.
const waitingBackupNamedAs = "%s on %s, waiting to start"

// WaitingBackup is one backup the dispatcher has not started.
type WaitingBackup struct {
	ID       string `json:"id"`
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
	// Target is the container, or the volume of a volume-only backup, by name.
	Target string `json:"target"`
	// ScheduleID is the schedule that queued the backup and ScheduleName its name. A
	// backup nobody scheduled has neither. One whose schedule has been deleted since,
	// or that the single schedule of older installs queued, has no name.
	ScheduleID   string `json:"schedule_id,omitempty"`
	ScheduleName string `json:"schedule_name,omitempty"`
	QueuedAt     int64  `json:"queued_at"`
	// NotBefore is the earliest moment the dispatcher may start the backup: the
	// jitter of a scheduled one, or the pause before the try after a failure (F26).
	NotBefore int64 `json:"not_before"`
	// Attempt is 1 for a first try, and more for the try after a failure.
	Attempt int `json:"attempt"`
}

type waitingBackupsAnswer struct {
	Waiting []WaitingBackup `json:"waiting"`
	// Held are the queued backups that came with a restored application backup:
	// none starts until somebody asks for it, and none counts as waiting.
	Held []WaitingBackup `json:"held"`
}

// waitingBackups describes the queue, most urgent first: the order the dispatcher
// starts backups in when no node, stack or start time holds one of them back.
func (s *Server) waitingBackups() []WaitingBackup {
	jobs := s.queuedMostUrgentFirst()
	waiting := make([]WaitingBackup, 0, len(jobs))
	if len(jobs) == 0 {
		return waiting
	}
	scheduleNames := s.scheduleNamesByID()
	for _, job := range jobs {
		waiting = append(waiting, WaitingBackup{
			ID: job.id, NodeID: job.nodeID, NodeName: job.nodeName,
			Target:       s.waitingTargetName(job),
			ScheduleID:   job.scheduleID,
			ScheduleName: scheduleNames[job.scheduleID],
			QueuedAt:     job.queuedAt.Unix(),
			NotBefore:    job.notBefore.Unix(),
			Attempt:      job.opts.Attempt + firstAttempt,
		})
	}
	return waiting
}

// queuedMostUrgentFirst is the queue as it stands, in the dispatcher's order of
// preference. Everything a caller reads of a job was set before the job was
// queued, so the jobs are read without the queue's lock once it has been copied.
func (s *Server) queuedMostUrgentFirst() []*queuedJob {
	s.queueMu.Lock()
	jobs := slices.Clone(s.queue)
	s.queueMu.Unlock()
	sort.Slice(jobs, func(one, other int) bool { return moreUrgent(jobs[one], jobs[other]) })
	return jobs
}

// scheduleNamesByID is the name of every saved schedule. The list is worth having
// without them, so a catalog that cannot be read costs the names and nothing else.
func (s *Server) scheduleNamesByID() map[string]string {
	rows, err := s.store.ListSchedules()
	if err != nil {
		log.Printf("queue: the names of the schedules of waiting backups: %v", err)
		return nil
	}
	names := make(map[string]string, len(rows))
	for _, row := range rows {
		names[row.ID] = scheduleFromRow(row).Name
	}
	return names
}

// waitingTargetName is what a waiting backup backs up: the volume of a volume-only
// backup, else the container as backupName knows it.
func (s *Server) waitingTargetName(job *queuedJob) string {
	if job.opts.VolumeOnly != "" {
		return job.opts.VolumeOnly
	}
	return s.backupName(job)
}

// waitingBackupNamed is what a backup backs up and where, while it waits in the
// queue. It is empty once the backup has started, and for an id no backup has. A
// backup that is cancelled while it waits never has a record, so this is all the
// audit trail has to say what it was.
func (s *Server) waitingBackupNamed(id string) string {
	job := s.queuedJob(id)
	if job == nil {
		return ""
	}
	return fmt.Sprintf(waitingBackupNamedAs, s.waitingTargetName(job), job.nodeName)
}

// queuedJob is the job with this id while it waits in the queue, and nil otherwise.
func (s *Server) queuedJob(id string) *queuedJob {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	for _, job := range s.queue {
		if job.id == id {
			return job
		}
	}
	return nil
}

// handleListWaitingBackups — GET /api/backups/queue. Names and times only: nothing
// of what a waiting backup was asked with, such as its destinations or its mounts.
func (s *Server) handleListWaitingBackups(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, waitingBackupsAnswer{Waiting: s.waitingBackups(), Held: s.heldBackups()})
}
