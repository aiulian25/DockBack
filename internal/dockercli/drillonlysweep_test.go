package dockercli

import (
	"context"
	"slices"
	"testing"
)

var everyStateOfAContainer = []string{stateRunning, stateCreated, stateExited, stateDead}

// sweepDrillLeftovers is what DockBack does on the node once it has started.
func (node *nodeDaemon) sweepDrillLeftovers() int {
	node.t.Helper()
	removed, err := RemoveDrillLeftovers(context.Background(), node.client)
	if err != nil {
		node.t.Errorf("the sweep of what drills left failed: %v", err)
	}
	return removed
}

// theDrillOnlySweepRunsDuringTheDrill has that sweep run in the middle of the
// node's next drill, and returns what it removed.
func (node *nodeDaemon) theDrillOnlySweepRunsDuringTheDrill() *[]removal {
	removedDuringTheDrill := &[]removal{}
	node.atTheDrillsNextStep = func() {
		node.sweepDrillLeftovers()
		*removedDuringTheDrill = node.removed()
	}
	return removedDuringTheDrill
}

// A DockBack that is killed in the middle of a drill leaves the drill's
// container running, and a node on which no backup runs kept it.
func TestTheDrillOnlySweepRemovesADrillsLeftoverWithItsVolumesWhateverItsState(t *testing.T) {
	for _, state := range everyStateOfAContainer {
		t.Run(state, func(t *testing.T) {
			node := aNodeThatHolds(t, aHelper(nameOfADrillThatIsGone, state))

			removed := node.sweepDrillLeftovers()

			want := []removal{{id: idOfTheListedContainer, withVolumes: true}}
			if got := node.removed(); !slices.Equal(got, want) {
				t.Errorf("removed %+v, want the drill's container with its volumes: %+v", got, want)
			}
			if removed != 1 {
				t.Errorf("the sweep says it removed %d, want 1", removed)
			}
		})
	}
}

// The sweep runs while backups may be starting. A backup's helper is not
// running between its create and its start, and it is that backup's to remove.
func TestTheDrillOnlySweepLeavesEveryOtherHelperWhateverItsState(t *testing.T) {
	for _, state := range everyStateOfAContainer {
		t.Run(state, func(t *testing.T) {
			node := aNodeThatHolds(t, aHelper(nameOfAnOrdinaryHelper, state))

			removed := node.sweepDrillLeftovers()

			if got := node.removed(); len(got) != 0 || removed != 0 {
				t.Errorf("a helper that is no drill's was removed: %+v (the sweep says %d)", got, removed)
			}
		})
	}
}

func TestTheDrillOnlySweepNeverRemovesAContainerWithoutTheHelperMark(t *testing.T) {
	for _, state := range everyStateOfAContainer {
		t.Run(state, func(t *testing.T) {
			operatorsOwn := heldContainer{id: idOfTheListedContainer, name: nameOfADrillThatIsGone, state: state}
			node := aNodeThatHolds(t, operatorsOwn)

			removed := node.sweepDrillLeftovers()

			if got := node.removed(); len(got) != 0 || removed != 0 {
				t.Errorf("a container of the operator's own was removed: %+v (the sweep says %d)", got, removed)
			}
		})
	}
}

// A drill asked for as soon as DockBack is up can be under way when the sweep
// runs.
func TestTheDrillOnlySweepLeavesADrillThatIsUnderWay(t *testing.T) {
	node := aNodeThatHolds(t)
	removedDuringTheDrill := node.theDrillOnlySweepRunsDuringTheDrill()

	node.runAVolumeDrill()

	if len(*removedDuringTheDrill) != 0 {
		t.Errorf("the sweep removed the container of a drill that was under way: %+v", *removedDuringTheDrill)
	}
	want := []removal{{id: idOfTheDrillsContainer, withVolumes: true}}
	if got := node.removed(); !slices.Equal(got, want) {
		t.Errorf("after the drill, removed %+v, want the drill's own removal: %+v", got, want)
	}
}
