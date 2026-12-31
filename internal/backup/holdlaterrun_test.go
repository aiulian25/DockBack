package backup

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"dockback/internal/store"
)

// A pause does not survive a restart of the container. A journal row for a pause
// made in one run must never unpause the container in a later run: that pause is
// somebody else's, made for a reason of their own.

func pauseRowFor(id, state string) store.WorkloadHold {
	return store.WorkloadHold{ID: "op:" + id, NodeID: "n1", ContainerID: id, Name: id, Kind: holdKindPause, State: state, PriorStartedAt: priorStart, CreatedAt: time.Now().Add(-time.Hour).Unix()}
}

func TestAPauseFromAnEarlierRunDoesNotUnpauseALaterOne(t *testing.T) {
	for _, state := range []string{holdStateAcquired, holdStateIntent} {
		t.Run(state, func(t *testing.T) {
			e, fake, alerts := holdEngine(t, map[string]map[string]any{
				"app": {"Running": true, "Paused": true, "StartedAt": laterStart},
			})
			addHolds(t, e, pauseRowFor("app", state))

			afterRestart(e).ReconcileWorkloadHolds(context.Background(), time.Now())

			if len(fake.calls) != 0 {
				t.Fatalf("the daemon was told %v; an operator's pause must be left alone", fake.calls)
			}
			if fake.states["app"]["Paused"] != true {
				t.Fatal("the container was unpaused")
			}
			if rows := listHolds(t, e); len(rows) != 0 {
				t.Fatalf("nothing of that operation is left to undo, yet the row stays: %+v", rows)
			}
			if len(*alerts) != 0 {
				t.Fatalf("nothing was done, so nothing should be announced: %v", *alerts)
			}
			e.ReconcileWorkloadHolds(context.Background(), muchLater())
			if len(fake.calls) != 0 {
				t.Fatalf("a later retry told the daemon %v", fake.calls)
			}
		})
	}
}

// The matching run, kept as the positive case: paused in the run the pause was
// made in, so it is released.
func TestAPauseFromTheSameRunIsStillReleased(t *testing.T) {
	e, fake, _ := holdEngine(t, map[string]map[string]any{
		"app": {"Running": true, "Paused": true, "StartedAt": priorStart},
	})
	addHolds(t, e, pauseRowFor("app", holdStateAcquired))

	afterRestart(e).ReconcileWorkloadHolds(context.Background(), time.Now())

	if !slices.Equal(fake.calls, []string{"unpause app"}) {
		t.Fatalf("calls = %v, want the one unpause", fake.calls)
	}
	if rows := listHolds(t, e); len(rows) != 0 {
		t.Fatalf("the settled row should be gone: %+v", rows)
	}
}

// When the run cannot be told apart, the pause is left as it is and somebody is
// told, in words about a pause.
func TestAPauseThatCannotBeTiedToARunWaitsForSomebody(t *testing.T) {
	e, fake, alerts := holdEngine(t, map[string]map[string]any{
		"app": {"Running": true, "Paused": true, "StartedAt": priorStart},
	})
	withoutAStartTime := pauseRowFor("app", holdStateAcquired)
	withoutAStartTime.PriorStartedAt = ""
	addHolds(t, e, withoutAStartTime)

	afterRestart(e).ReconcileWorkloadHolds(context.Background(), time.Now())

	if len(fake.calls) != 0 {
		t.Fatalf("the daemon was told %v", fake.calls)
	}
	row := onlyHold(t, e)
	if !row.NeedsOperator || !strings.Contains(row.Outcome, "it is paused") || !strings.Contains(row.Outcome, "Unpause it") {
		t.Fatalf("the row must wait for somebody and say what to do: %+v", row)
	}
	if len(*alerts) != 1 || !strings.Contains((*alerts)[0], "Container left paused") {
		t.Fatalf("alerts = %v", *alerts)
	}
}
