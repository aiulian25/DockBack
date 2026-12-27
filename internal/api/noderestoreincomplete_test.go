package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"dockback/internal/backup"
)

func TestNodeRecoveryContinuesAfterIncompleteHostFiles(t *testing.T) {
	for _, laterFailure := range []bool{false, true} {
		t.Run(fmt.Sprintf("later service failure=%v", laterFailure), func(t *testing.T) {
			s := historyServer(t)
			const runID = "node:recovery"
			ctx, finish, ok := s.beginRestoreRun(context.Background(), runID, "node recovery", "", time.Minute, clientExecutionID)
			if !ok {
				t.Fatal("restore run was not admitted")
			}
			defer finish()
			var attempted []string
			run := nodeRestoreRun{
				SourceID: "source", TargetID: "target", TargetName: "destination", LogID: runID,
				Plan: []runbookService{{Container: "first"}, {Container: "second"}, {Container: "third"}},
			}
			s.executeNodeRestore(ctx, run, func(unit nodeRestoreUnit) error {
				name := unit.Services[0].Container
				attempted = append(attempted, name)
				if name == "first" {
					return fmt.Errorf("%w: /srv/first/compose.yml was not written", backup.ErrRestoreIncomplete)
				}
				if laterFailure && name == "second" {
					return errors.New("database import failed")
				}
				return nil
			})
			got, err := s.store.GetRestoreExecution(runID, clientExecutionID)
			if err != nil {
				t.Fatal(err)
			}
			wantOutcome, wantAttempts := runOutcomeIncomplete, 3
			if laterFailure {
				wantOutcome, wantAttempts = runOutcomeFailed, 2
			}
			if got.Outcome != wantOutcome || len(attempted) != wantAttempts {
				t.Fatalf("outcome=%s attempted=%v, want %s and %d attempts", got.Outcome, attempted, wantOutcome, wantAttempts)
			}
			if !strings.Contains(got.Message, "first") || !strings.Contains(got.Message, "/srv/first/compose.yml") {
				t.Fatalf("the completed node run lost its host-file gaps: %s", got.Message)
			}
			if laterFailure && !strings.Contains(got.Message, "database import failed") {
				t.Fatalf("the host-file gap masked a later service failure: %s", got.Message)
			}
		})
	}
}
