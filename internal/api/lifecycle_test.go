package api

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dockback/internal/notify"
	"dockback/internal/store"
)

const (
	// admissionRaceRounds and admissionRaceWorkers are enough for admissions to land
	// on both sides of shutdown beginning, in every run.
	admissionRaceRounds  = 200
	admissionRaceWorkers = 16
)

// mustAdmit claims one piece of owned work on a server that is running.
func mustAdmit(t *testing.T, s *Server) (end func()) {
	t.Helper()
	end, admitted := s.admitWork()
	if !admitted {
		t.Fatal("work must be admitted while DockBack is running")
	}
	return end
}

func TestShutdownWaitsForOwnedWorkAndCancelsIt(t *testing.T) {
	s := &Server{store: testStore(t)}
	end := mustAdmit(t, s)
	root := s.rootContext()
	done := make(chan error, 1)
	go func() { done <- s.Shutdown(context.Background()) }()

	select {
	case <-root.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown must cancel what is running")
	}
	select {
	case err := <-done:
		t.Fatalf("shutdown returned before the work finished cleaning up: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	end()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("a clean drain returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown never saw the work end")
	}
}

func TestShutdownReportsTheDeadlineApartFromACleanDrain(t *testing.T) {
	s := &Server{store: testStore(t)}
	defer mustAdmit(t, s)()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	if err := s.Shutdown(ctx); !errors.Is(err, ErrDrainDeadline) {
		t.Errorf("got %v, want ErrDrainDeadline", err)
	}
}

func TestShutdownWithNothingRunningReturnsAtOnce(t *testing.T) {
	s := &Server{store: testStore(t)}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Errorf("got %v", err)
	}
	if !s.isStopping() {
		t.Error("nothing should be claimed after shutdown begins")
	}
}

func TestNoJobIsClaimedOnceShutdownBegins(t *testing.T) {
	s := &Server{queue: []*queuedJob{{id: "j1", nodeID: "n1"}}}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if job, _, _ := s.takeEligible(); job != nil {
		t.Errorf("claimed %v after shutdown began", job.id)
	}
}

func TestARestoreCannotStartOnceShutdownBegins(t *testing.T) {
	s := &Server{store: testStore(t)}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := s.beginRestoreRun(context.Background(), "b1", "app", "n1", time.Minute, ""); ok {
		t.Error("a restore started after shutdown began")
	}
}

func TestShutdownCancelsARestoreRun(t *testing.T) {
	s := &Server{store: testStore(t)}
	ctx, finish, ok := s.beginRestoreRun(context.Background(), "b1", "app", "n1", time.Hour, "")
	if !ok {
		t.Fatal("the restore should start")
	}
	done := make(chan error, 1)
	go func() { done <- s.Shutdown(context.Background()) }()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the restore's context must end with the process")
	}
	finish()
	if err := <-done; err != nil {
		t.Errorf("got %v", err)
	}
}

// DBC-009: counting alone let work start in the moment after shutdown had found
// nothing running. Refusing is part of the same step now.
func TestWorkIsRefusedOnceShutdownHasBegun(t *testing.T) {
	s := &Server{}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	if _, admitted := s.admitWork(); admitted {
		t.Error("work was admitted after shutdown had begun")
	}
}

// Admissions racing shutdown land on one side or the other: counted, and then the
// drain waits for the work's last write, or refused. Run with -race.
func TestWorkAdmittedAsShutdownBeginsIsDrainedOrRefused(t *testing.T) {
	for round := 0; round < admissionRaceRounds; round++ {
		s := &Server{}
		var writing atomic.Int64
		var workers sync.WaitGroup
		begin := make(chan struct{})
		for worker := 0; worker < admissionRaceWorkers; worker++ {
			workers.Add(1)
			go func() {
				defer workers.Done()
				<-begin
				end, admitted := s.admitWork()
				if !admitted {
					return
				}
				defer end()
				writing.Add(1)
				runtime.Gosched()
				writing.Add(-1)
			}()
		}
		close(begin)

		err := s.Shutdown(context.Background())

		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if still := writing.Load(); still != 0 {
			t.Fatalf("round %d: the drain returned with %d piece(s) of work still writing", round, still)
		}
		if _, admitted := s.admitWork(); admitted {
			t.Fatalf("round %d: work was admitted after the drain had returned", round)
		}
		workers.Wait()
	}
}

// Ending the same work twice must not end someone else's: the drain would return
// under whatever was still running.
func TestEndingWorkTwiceCountsOnce(t *testing.T) {
	s := &Server{}
	endFirst := mustAdmit(t, s)
	endSecond := mustAdmit(t, s)
	endFirst()
	endFirst()

	drained := drainInBackground(s)

	mustStillBeDraining(t, drained, "the second piece of work had not ended")
	endSecond()
	mustHaveDrained(t, drained)
}

// The background passes that touch a container or a destination are owned work
// too. Without an engine a pass that began would panic, so these show that none does.
func TestNoBackgroundPassStartsOnceShutdownHasBegun(t *testing.T) {
	s := &Server{}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	s.retryHoldsOnce(time.Now())
	s.drainOffsiteOnce(time.Now())
}

// anomalousBackup is a finished backup five times the size of the container's
// eight earlier ones, which is drift worth a warning.
func anomalousBackup(t *testing.T, st *store.Store) *store.Backup {
	t.Helper()
	save := func(id string, createdAt, size int64) *store.Backup {
		b := &store.Backup{ID: id, NodeID: "n1", TargetName: "paperless", Status: "success", CreatedAt: createdAt}
		if err := st.CreateBackup(b); err != nil {
			t.Fatal(err)
		}
		b.SizeBytes, b.DurationMs = size, 10000
		if err := st.UpdateBackup(b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	for i := 0; i < 8; i++ {
		save(idFor("p", i), int64(100+i), gb)
	}
	return save("p-new", 200, 5*gb)
}

func anomalyWarned(st *store.Store) bool {
	stamp, _ := st.GetSetting(alertKey(notify.KindBackupAnomaly, "n1\x00paperless"), "0")
	return stamp != "0"
}

func anomalyServer(t *testing.T) *Server {
	t.Helper()
	return &Server{store: testStore(t), notifier: notify.New(func() (notify.Config, error) { return notify.Config{}, nil }, nil)}
}

// The drift check a finished backup starts beside its run is owned work, so what
// it writes is in the catalog before the drain returns.
func TestTheDriftCheckBesideARunIsDrained(t *testing.T) {
	s := anomalyServer(t)

	s.checkAnomalyBesideTheRun(anomalousBackup(t, s.store))
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	if !anomalyWarned(s.store) {
		t.Error("the drain returned before the drift check had written its warning")
	}
}

// A backup that finishes during shutdown is still checked: under its run's own
// count, before the run returns.
func TestABackupFinishingDuringShutdownIsStillCheckedForDrift(t *testing.T) {
	s := anomalyServer(t)
	finished := anomalousBackup(t, s.store)
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	s.checkAnomalyBesideTheRun(finished)

	if !anomalyWarned(s.store) {
		t.Error("the drift check was skipped because DockBack was stopping")
	}
}
