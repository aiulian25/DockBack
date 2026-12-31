package api

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// FIX-039. The application backup's ticks are owned work: one that arrives
// after shutdown has begun does nothing, and one already running is waited for.

func TestALateApplicationBackupTickWritesNothing(t *testing.T) {
	s := appBackupWatchServer(t)
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	// The first backup is due: an unstopped tick would take it now.
	s.appBackupTick(time.Now())
	s.appBackupDrillTick()

	// The folder itself is made by the first backup: not there is nothing written.
	files, err := os.ReadDir(s.appBackupDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(files) != 0 || appBackupCount(t, s) != 0 {
		t.Fatalf("a tick after shutdown wrote %d file(s) and %d backup record(s)", len(files), appBackupCount(t, s))
	}
	if lastRun, _ := s.store.GetSetting(appBackupLastRunKey, ""); lastRun != "" {
		t.Errorf("the late tick must not record a run it did not make: %q", lastRun)
	}
}

func TestShutdownWaitsForAnApplicationBackupThatIsRunning(t *testing.T) {
	s := appBackupWatchServer(t)
	// A tick that has been admitted and has not finished.
	end, admitted := s.admitWork()
	if !admitted {
		t.Fatal("work is admitted before shutdown")
	}
	brief, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := s.Shutdown(brief); !errors.Is(err, ErrDrainDeadline) {
		t.Fatalf("shutdown must wait for the running tick, got %v", err)
	}
	end()
	if err := s.Shutdown(context.Background()); err != nil {
		t.Errorf("once the tick has finished, shutdown returns: %v", err)
	}
}

// What a tick does is inside its admission, so the wait above covers the write.
func TestTheTickAdmitsItselfBeforeItReadsOrWrites(t *testing.T) {
	source, err := os.ReadFile("appbackup.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, tick := range []string{"func (s *Server) appBackupTick(now time.Time) {", "func (s *Server) appBackupDrillTick() {"} {
		start := strings.Index(string(source), tick)
		if start < 0 {
			t.Fatalf("%q not found", tick)
		}
		body := string(source)[start:]
		admit, firstRead := strings.Index(body, "s.admitWork()"), strings.Index(body, "s.store.")
		load := strings.Index(body, "s.loadAppBackupSchedule()")
		if admit < 0 || admit > firstRead || (load > 0 && admit > load) {
			t.Errorf("%s must admit its work before touching the catalog", tick)
		}
	}
	loop := string(source)[strings.Index(string(source), "func (s *Server) startAppBackupSchedule() {"):]
	if !strings.Contains(loop[:strings.Index(loop, "\n}\n")], "s.rootContext().Done()") {
		t.Error("the ticker must stop when the server does")
	}
}

// A change that was pending when the process stopped is backed up by the next one.
func TestAChangePendingAtShutdownIsBackedUpAfterTheRestart(t *testing.T) {
	s := appBackupWatchServer(t)
	s.appBackupTick(time.Now())
	taken := appBackupCount(t, s)
	if err := s.store.Audit("admin", "settings.update", "x", ""); err != nil {
		t.Fatal(err)
	}
	settled := time.Now().Add(appBackupConfigQuiet + time.Minute)
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.appBackupTick(settled)
	if appBackupCount(t, s) != taken {
		t.Fatal("the stopping process must not take the backup")
	}

	// The next process: the same catalog and folders, a new server.
	restarted := &Server{store: s.store, bcast: newBroadcaster(16), cfg: s.cfg, engine: s.engine, notifier: s.notifier}
	restarted.appBackupTick(settled)
	if got := appBackupCount(t, restarted); got != taken+1 {
		t.Fatalf("the pending change must be backed up after the restart: %d, want %d", got, taken+1)
	}
}
