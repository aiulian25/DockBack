package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dockback/internal/store"
)

// The console names each restore it starts and follows that name: live, and
// again by asking for it after a dropped connection. A standalone volume restore
// was registered under a name the server made up, so the console's own name
// matched nothing and a console that missed the last lines waited for ever.

const (
	volumeBackupID     = "bk-volume"
	secondExecutionID  = "fedcba9876543210fedcba9876543210"
	volumeRestoreWait  = 10 * time.Second
	volumeRestoreEvent = "run.done"
)

// restoreVolumeAndWait starts a standalone volume restore under the console's
// name and returns the completion the server announced for it. The restore has
// nothing to restore from, so it ends at once; what matters is whose name it
// ends under.
func restoreVolumeAndWait(t *testing.T, s *Server, proposedExecutionID string) runDoneEvent {
	t.Helper()
	channel, _ := s.bcast.subscribe()
	defer s.bcast.unsubscribe(channel)
	backup := &store.Backup{ID: volumeBackupID, TargetName: "volume:photos"}
	request := restoreReq{NodeID: "n1", Confirm: true, ExecutionID: proposedExecutionID}
	rec := httptest.NewRecorder()

	s.restoreVolumeBackup(rec, httptest.NewRequest(http.MethodPost, "/api/backups/"+volumeBackupID+"/restore", strings.NewReader("{}")), backup, request)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("the restore was not accepted: %d %s", rec.Code, rec.Body.String())
	}
	deadline := time.After(volumeRestoreWait)
	for {
		select {
		case message := <-channel:
			if message.event != volumeRestoreEvent {
				continue
			}
			var done runDoneEvent
			if err := json.Unmarshal([]byte(message.data), &done); err != nil {
				t.Fatal(err)
			}
			s.waitForRestoreToLeave(t, volumeBackupID)
			return done
		case <-deadline:
			t.Fatal("the restore never announced how it ended")
		}
	}
}

func (s *Server) waitForRestoreToLeave(t *testing.T, id string) {
	t.Helper()
	deadline := time.Now().Add(volumeRestoreWait)
	for time.Now().Before(deadline) {
		s.restoreMu.Lock()
		_, running := s.restores[id]
		s.restoreMu.Unlock()
		if !running && s.locks.acquireRestore(stackKey("n1", "", "volume:photos")) {
			s.locks.releaseRestore(stackKey("n1", "", "volume:photos"))
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the restore is still registered")
}

func volumeRestoreServer(t *testing.T) *Server {
	t.Helper()
	s := nodeBackupServer(t)
	s.bcast = newBroadcaster(64)
	return s
}

func volumeRestoreStatus(t *testing.T, s *Server, executionID string) (int, store.RestoreExecution) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/restores/"+volumeBackupID+"/status?execution="+executionID, nil)
	r.SetPathValue("id", volumeBackupID)
	rec := httptest.NewRecorder()
	s.handleRestoreStatus(rec, r)
	var execution store.RestoreExecution
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &execution); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Code, execution
}

func TestAVolumeRestoreEndsUnderTheNameTheConsoleGaveIt(t *testing.T) {
	s := volumeRestoreServer(t)

	announced := restoreVolumeAndWait(t, s, clientExecutionID)

	if announced.ExecutionID != clientExecutionID {
		t.Fatalf("announced under %q, the console follows %q", announced.ExecutionID, clientExecutionID)
	}
	code, afterReconnect := volumeRestoreStatus(t, s, clientExecutionID)
	if code != http.StatusOK {
		t.Fatalf("a console that reconnects and asks for its own run gets %d", code)
	}
	if afterReconnect.Outcome != announced.Outcome || afterReconnect.Outcome == store.RestoreExecutionRunning {
		t.Fatalf("asked afterwards: %q, announced live: %q", afterReconnect.Outcome, announced.Outcome)
	}
}

func TestRepeatedVolumeRestoresKeepSeparateNames(t *testing.T) {
	s := volumeRestoreServer(t)

	first := restoreVolumeAndWait(t, s, clientExecutionID)
	second := restoreVolumeAndWait(t, s, secondExecutionID)

	if first.ExecutionID != clientExecutionID || second.ExecutionID != secondExecutionID {
		t.Fatalf("announced %q then %q", first.ExecutionID, second.ExecutionID)
	}
	for _, executionID := range []string{clientExecutionID, secondExecutionID} {
		if code, _ := volumeRestoreStatus(t, s, executionID); code != http.StatusOK {
			t.Errorf("run %s is no longer answerable: %d", executionID, code)
		}
	}
}

// An older console sends no name. The server still makes one up, announces it
// and answers for it.
func TestAVolumeRestoreWithoutANameGetsOneFromTheServer(t *testing.T) {
	s := volumeRestoreServer(t)

	announced := restoreVolumeAndWait(t, s, "")

	if !executionIDPattern.MatchString(announced.ExecutionID) {
		t.Fatalf("no usable name was issued: %q", announced.ExecutionID)
	}
	if code, _ := volumeRestoreStatus(t, s, announced.ExecutionID); code != http.StatusOK {
		t.Fatalf("the issued name is not answerable: %d", code)
	}
}
