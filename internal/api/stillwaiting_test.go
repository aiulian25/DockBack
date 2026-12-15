package api

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"dockback/internal/backup"
)

// ---------------------------------------------------------------------------
// SO-5 and SO-3: a schedule queues no second backup of a container while the one
// it queued earlier has not started, and a run asked for by hand a second time
// backs nothing up twice. They drive the scheduler on the fleet of
// schedule_test.go, and step its clock a day at a time for the windows.
// ---------------------------------------------------------------------------

const (
	windowsWhileNothingStarts = 5
	runsAskedForAtOnce        = 8
	otherScheduleID           = "weekly"
	operationsLogOfSchedules  = "ops:schedule"
	stillWaitingSaid          = "Not queuing a second backup of"
	alreadyRunningSaid        = "the backup this schedule queued for it is still running"
	noContainersDetail        = "0 containers"
	twoContainersDetail       = "2 containers"
	retryIsDueIn              = time.Minute
)

var errNodeBlip = errors.New("the node did not answer")

func wholeFirstNode() ScheduleTarget { return ScheduleTarget{NodeID: scheduleNodeOne} }

func webByName() ScheduleTarget {
	return ScheduleTarget{NodeID: scheduleNodeOne, ContainerName: webContainer.name}
}

func scheduleByHand(id string) Schedule {
	return Schedule{ID: id, Name: scheduleByHandName, Targets: []ScheduleTarget{wholeFirstNode()}}
}

// windowFires is the scheduler's tick at the schedule's window that many days on:
// what schedulerTick does, at an instant of the test's choosing.
func windowFires(s *Server, daysOn int) {
	now := time.Now().AddDate(0, 0, daysOn)
	s.fireDueSchedules(now)
	s.handOutOwedWindows(now)
}

// waitingContainers is the container of every backup the dispatcher has not started.
func waitingContainers(s *Server) []string {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	containers := []string{}
	for _, job := range s.queue {
		containers = append(containers, job.opts.ContainerID)
	}
	slices.Sort(containers)
	return containers
}

func mustBeWaiting(t *testing.T, s *Server, why string, want ...string) {
	t.Helper()
	if waiting := waitingContainers(s); !slices.Equal(waiting, want) {
		t.Fatalf("%s: %v are waiting, want %v", why, waiting, want)
	}
}

// dispatcherStarts is the dispatcher claiming the most urgent backup that waits:
// from then on it is running, as far as the queue knows. The returned function is
// the run ending.
func dispatcherStarts(t *testing.T, s *Server) (started *queuedJob, over func()) {
	t.Helper()
	job, slot, _ := s.takeEligible()
	if job == nil {
		t.Fatal("no waiting backup could be started")
	}
	end := sync.OnceFunc(func() {
		s.locks.releaseBackup(job.stackKey, job.ctrKey)
		slot.release()
		s.jobMu.Lock()
		delete(s.jobs, job.id)
		s.jobMu.Unlock()
		job.endOp()
	})
	t.Cleanup(end)
	return job, end
}

// scheduleLines counts the lines the scheduler logged at a level that say a thing.
func (f *scheduleFleet) scheduleLines(level, saying string) int {
	f.t.Helper()
	lines, err := f.store.GetRunLog(operationsLogOfSchedules)
	if err != nil {
		f.t.Fatal(err)
	}
	said := 0
	for _, line := range lines {
		if line.Level == level && strings.Contains(line.Msg, saying) {
			said++
		}
	}
	return said
}

// SO-5: every window that fired while the last backup had not started queued one
// more, without limit.
func TestAWindowWhoseLastBackupHasNotStartedQueuesNoSecond(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer, dbContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, wholeFirstNode())
	s := f.start()
	windowFires(s, 0)
	mustBeWaiting(t, s, "the first window queues a backup of each container", dbContainer.id, webContainer.id)

	for daysOn := 1; daysOn <= windowsWhileNothingStarts; daysOn++ {
		windowFires(s, daysOn)
	}

	mustBeWaiting(t, s, "windows that fire while the backups have not started queue no second ones", dbContainer.id, webContainer.id)
	f.mustHaveQueued("the catalog's queue holds what the dispatcher holds", dbContainer.id, webContainer.id)
	if said, want := f.scheduleLines("WARN", stillWaitingSaid), 2*windowsWhileNothingStarts; said != want {
		t.Errorf("%d warning(s) say a container was left out, want one for each container at each window: %d", said, want)
	}
}

// The normal path: once a backup has started, the next window queues the next one.
func TestAWindowQueuesAgainOnceItsLastBackupHasStarted(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer, dbContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, wholeFirstNode())
	s := f.start()
	windowFires(s, 0)
	started, _ := dispatcherStarts(t, s)
	stillWaiting := waitingContainers(s)

	windowFires(s, 1)

	want := append([]string{started.opts.ContainerID}, stillWaiting...)
	slices.Sort(want)
	mustBeWaiting(t, s, "the container whose backup started gets its next one, the other does not", want...)
}

func TestAWindowWithNothingWaitingSaysNothing(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, wholeFirstNode())
	s := f.start()

	windowFires(s, 0)

	mustBeWaiting(t, s, "the window queues its backup", webContainer.id)
	if said := f.scheduleLines("WARN", stillWaitingSaid); said != 0 {
		t.Errorf("%d warning(s) say a container was left out, want none", said)
	}
}

// Neighbours: only the same schedule's backup holds a window back. Another
// schedule's, and one that nobody scheduled, do not.
func TestAWindowIsNotHeldBackByAnotherSchedulesBackupNorAnUnscheduledOne(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, wholeFirstNode())
	s := f.start()
	s.runScheduleTargets(scheduleByHand(otherScheduleID))
	s.enqueueBackup("node-"+scheduleNodeOne, backup.Options{NodeID: scheduleNodeOne, ContainerID: webContainer.id}, prioInteractive)

	windowFires(s, 0)

	mustBeWaiting(t, s, "the window queues its own backup beside the other two", webContainer.id, webContainer.id, webContainer.id)
}

// A schedule that reaches a container twice, by its name and through its whole
// server, used to queue two backups of it at every window. The second is the
// schedule's own backup of the container, still waiting, so it is left out; and
// nothing is said, because the same window queued it and nobody need act.
func TestAWindowOfAScheduleThatReachesAContainerTwiceQueuesOneBackupOfIt(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, wholeFirstNode(), webByName())
	s := f.start()

	windowFires(s, 0)

	mustBeWaiting(t, s, "the window queues one backup of the container it reaches twice", webContainer.id)
	if said := f.scheduleLines("WARN", stillWaitingSaid); said != 0 {
		t.Errorf("%d warning(s) about a backup this very window queued, want none", said)
	}
}

// The same for a run asked for by hand.
func TestARunByHandOfAScheduleThatReachesAContainerTwiceQueuesOneBackupOfIt(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	s := f.start()
	reachesItTwice := scheduleByHand(scheduleTestID)
	reachesItTwice.Targets = append(reachesItTwice.Targets, webByName())

	s.runScheduleTargets(reachesItTwice)

	mustBeWaiting(t, s, "the run queues one backup of the container it reaches twice", webContainer.id)
	if said := f.scheduleLines("INFO", stillWaitingSaid); said != 0 {
		t.Errorf("%d line(s) about a backup this very run queued, want none", said)
	}
}

// The queue is read back at start, with the schedule each backup was queued for.
func TestABackupThatWaitedThroughARestartStillHoldsItsNextWindowBack(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, wholeFirstNode())
	windowFires(f.start(), 0)
	restarted := f.start()
	restarted.resumeQueuedJobs()
	mustBeWaiting(t, restarted, "the next start takes the queue up again", webContainer.id)

	windowFires(restarted, 1)

	mustBeWaiting(t, restarted, "the window after the restart queues no second backup", webContainer.id)
}

// F26 queues a fresh attempt after a transient failure. It is still the schedule's
// backup of the container.
func TestABackupWaitingForItsRetryHoldsItsNextWindowBack(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, wholeFirstNode())
	s := f.start()
	windowFires(s, 0)
	failed, over := dispatcherStarts(t, s)
	s.scheduleBackupRetry(failed, errNodeBlip, retryIsDueIn)
	over()
	mustBeWaiting(t, s, "the fresh attempt waits for its turn", webContainer.id)

	windowFires(s, 1)

	mustBeWaiting(t, s, "the window queues no second backup beside the retry", webContainer.id)
}

// SO-3: a run asked for again, after the answer to the first was lost, queued
// every target a second time.
func TestARunAskedForByHandASecondTimeBacksNothingUpTwice(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer, dbContainer)
	s := f.start()
	s.runScheduleTargets(scheduleByHand(scheduleTestID))
	mustBeWaiting(t, s, "the run queues a backup of each container", dbContainer.id, webContainer.id)

	s.runScheduleTargets(scheduleByHand(scheduleTestID))

	mustBeWaiting(t, s, "the same run asked for again queues nothing more", dbContainer.id, webContainer.id)
	if !f.audited(scheduleRunAction, scheduleByHandName, twoContainersDetail) || !f.audited(scheduleRunAction, scheduleByHandName, noContainersDetail) {
		t.Error("the first run is audited with the two containers it started, and the second with none")
	}
	if said := f.scheduleLines("INFO", stillWaitingSaid); said != 2 {
		t.Errorf("%d line(s) say why a container was left out of the second run, want 2", said)
	}
}

// A backup the dispatcher has started is no longer waiting: the second request
// must find it all the same.
func TestARunAskedForByHandLeavesOutAContainerWhoseBackupIsRunning(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	s := f.start()
	s.runScheduleTargets(scheduleByHand(scheduleTestID))
	_, over := dispatcherStarts(t, s)

	s.runScheduleTargets(scheduleByHand(scheduleTestID))

	mustBeWaiting(t, s, "nothing is queued behind the backup that is running")
	if said := f.scheduleLines("INFO", alreadyRunningSaid); said != 1 {
		t.Errorf("%d line(s) say the container's backup is already running, want 1", said)
	}

	over()
	s.runScheduleTargets(scheduleByHand(scheduleTestID))

	mustBeWaiting(t, s, "once that backup is over, a run asked for by hand queues the next one", webContainer.id)
}

// Neighbours: only this schedule's own backup holds its run by hand back. One
// that another schedule queued, or that a person asked for on the container's
// page, may go to other destinations, so the run queues its own beside it,
// whether that one is running or waiting.
func TestARunAskedForByHandIsNotHeldBackByABackupSomebodyElseAskedFor(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	s := f.start()
	s.runScheduleTargets(scheduleByHand(otherScheduleID))
	dispatcherStarts(t, s)
	s.enqueueBackup("node-"+scheduleNodeOne, backup.Options{NodeID: scheduleNodeOne, ContainerID: webContainer.id}, prioInteractive)

	s.runScheduleTargets(scheduleByHand(scheduleTestID))

	mustBeWaiting(t, s, "the run queues its own backup beside the one a person asked for, while the other schedule's runs", webContainer.id, webContainer.id)
}

// A backup that was cancelled while it waited is over: asking again queues a new one.
func TestARunAskedForByHandAfterItsBackupWasCancelledQueuesANewOne(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	s := f.start()
	s.runScheduleTargets(scheduleByHand(scheduleTestID))
	waiting := s.waitingForSchedule(scheduleTestID, backup.Options{NodeID: scheduleNodeOne, ContainerID: webContainer.id})
	if waiting == nil || !s.cancelBackup(waiting.id) {
		t.Fatal("the schedule's waiting backup could not be cancelled")
	}
	mustBeWaiting(t, s, "the cancelled backup has left the queue")

	s.runScheduleTargets(scheduleByHand(scheduleTestID))

	mustBeWaiting(t, s, "a run asked for after the cancel queues a new backup", webContainer.id)
}

// Two requests a moment apart: the second arrives while the first is still asking
// the node what to back up.
func TestRunsAskedForAtTheSameMomentQueueEachContainerOnce(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer, dbContainer)
	s := f.start()
	var asked sync.WaitGroup
	for range runsAskedForAtOnce {
		asked.Go(func() { s.runScheduleTargets(scheduleByHand(scheduleTestID)) })
	}
	asked.Wait()

	mustBeWaiting(t, s, "however many requests arrive together, each container is queued once", dbContainer.id, webContainer.id)
}

// The deprecated single schedule has no id of its own, and is asked for through
// its own route.
func TestTheSingleScheduleAskedForASecondTimeBacksNothingUpTwice(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	s := f.start()
	single := Policy{Schedule: scheduleByHand("")}
	s.runSchedule(single)

	s.runSchedule(single)

	mustBeWaiting(t, s, "the same run asked for again queues nothing more", webContainer.id)
}

// A backup that nobody scheduled carries no schedule, so it is never taken for one
// a schedule is waiting on.
func TestABackupNobodyScheduledIsNoSchedulesWaitingBackup(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	s := f.start()
	options := backup.Options{NodeID: scheduleNodeOne, ContainerID: webContainer.id}
	s.enqueueBackup("node-"+scheduleNodeOne, options, prioInteractive)

	if waiting := s.waitingForSchedule("", options); waiting != nil {
		t.Errorf("the backup %s is taken for one a schedule queued", waiting.id)
	}
	if waiting := s.waitingForSchedule(scheduleTestID, options); waiting != nil {
		t.Errorf("the backup %s is taken for one the schedule %s queued", waiting.id, scheduleTestID)
	}
	rows, err := f.store.ListQueuedJobs()
	if err != nil || len(rows) != 1 {
		t.Fatalf("the catalog's queue holds %d row(s), want 1 (%v)", len(rows), err)
	}
	if rows[0].ScheduleID != "" {
		t.Errorf("the catalog records the schedule %q for a backup nobody scheduled", rows[0].ScheduleID)
	}
}

func TestTheCatalogRecordsTheScheduleABackupWasQueuedFor(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, wholeFirstNode())
	s := f.start()
	windowFires(s, 0)
	s.runScheduleTargets(scheduleByHand(otherScheduleID))

	rows, err := f.store.ListQueuedJobs()
	if err != nil {
		t.Fatal(err)
	}
	recorded := []string{}
	for _, row := range rows {
		recorded = append(recorded, row.ScheduleID)
	}
	slices.Sort(recorded)
	if want := []string{scheduleTestID, otherScheduleID}; !slices.Equal(recorded, want) {
		t.Errorf("the queued backups are recorded for %v, want %v: one queued by a window and one by hand", recorded, want)
	}
}
