package dockercli

import "testing"

const nameOfADrillThatJustEnded = "dockback-drill-ba9876543210"

// aRefreshSeesTheDrillsContainer reports whether a refresh of the node, whose
// inventory lists the drill's container, is told that a drill left it behind.
func (node *nodeDaemon) aRefreshSeesTheDrillsContainer() bool {
	return TakeDrillsLeftBehindAmong([]*Container{{Name: node.nameTheDrillAskedFor}})
}

// wantTheDrillsContainerToldOfOnce fails the test unless one refresh, and no
// second one, is told of the container.
func (node *nodeDaemon) wantTheDrillsContainerToldOfOnce() {
	node.t.Helper()
	if !node.aRefreshSeesTheDrillsContainer() {
		node.t.Fatal("the drill could not remove its container, and a refresh that sees it is not told so")
	}
	if node.aRefreshSeesTheDrillsContainer() {
		node.t.Error("a second refresh is told of the same container: the node would be swept for it at every refresh")
	}
}

// A drill whose own removal fails was over all the same, and nothing was told.
// On a node that had been swept already, its container stayed until the next
// backup on the node, or the next start.
func TestAContainerAVolumeDrillCouldNotRemoveIsToldOfOnce(t *testing.T) {
	node := aNodeThatHolds(t)
	node.refusesNextRemoval = true

	node.runAVolumeDrill()

	node.wantTheDrillsContainerToldOfOnce()
}

func TestAContainerADatabaseDrillCouldNotRemoveIsToldOfOnce(t *testing.T) {
	node := aNodeThatHolds(t)
	node.refusesNextRemoval = true

	node.runADatabaseDrill()

	node.wantTheDrillsContainerToldOfOnce()
}

func TestAContainerItsDrillRemovedIsNotToldOf(t *testing.T) {
	node := aNodeThatHolds(t)

	node.runAVolumeDrill()

	if node.aRefreshSeesTheDrillsContainer() {
		t.Error("the drill removed its container, and a refresh is told that it was left behind")
	}
}

// The refresh that is told of the container starts a sweep, and the sweep
// passes over a container whose drill is under way. A drill is otherwise over
// only when it returns, which is after its container's removal has failed.
func TestTheDrillIsOverBeforeItsContainerIsToldOf(t *testing.T) {
	node := aNodeThatHolds(t, aHelper(nameOfADrillThatJustEnded, stateRunning))
	node.refusesNextRemoval = true
	inventory := []*Container{{Name: nameOfADrillThatJustEnded}}
	theDrillWasOver, toldOfBeforeThat := false, false
	theDrillIsOver := func() {
		theDrillWasOver = true
		toldOfBeforeThat = TakeDrillsLeftBehindAmong(inventory)
	}

	endDrillContainer(node.client, idOfTheListedContainer, nameOfADrillThatJustEnded, theDrillIsOver)

	toldOfAfterThat := TakeDrillsLeftBehindAmong(inventory)
	if !theDrillWasOver {
		t.Fatal("the container could not be removed, and its drill is still under way: the sweep for it would pass over it")
	}
	if toldOfBeforeThat || !toldOfAfterThat {
		t.Errorf("told of before the drill was over: %v, and after: %v; want only after", toldOfBeforeThat, toldOfAfterThat)
	}
}

// A drill's container that this process did not make may be the drill of
// another DockBack on the same daemon, under way.
func TestADrillsContainerOfAnotherProcessIsNotToldOf(t *testing.T) {
	inventory := []*Container{{Name: nameOfADrillThatIsGone}, {Name: nameOfAnOrdinaryHelper}}

	if TakeDrillsLeftBehindAmong(inventory) {
		t.Error("a refresh is told that a drill of this process left a container that no drill of this process made")
	}
}
