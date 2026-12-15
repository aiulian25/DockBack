package api

import (
	"slices"
	"testing"
	"time"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

const (
	stateOfARunningContainer = "running"
	stateOfAnExitedContainer = "exited"
	operatorsContainerName   = "app"
	leftoverHelperName       = "sad_leftover"
)

func helperIn(state, name string) *dockercli.Container {
	return &dockercli.Container{ID: name + "-id", Name: name, State: state, Helper: true}
}

func operatorsRunningContainer() *dockercli.Container {
	return &dockercli.Container{ID: operatorsContainerName + "-id", Name: operatorsContainerName, State: stateOfARunningContainer}
}

func wholeServerSchedule() Schedule {
	return Schedule{Targets: []ScheduleTarget{{NodeID: nodeWithAHelper}}, IncludeStopped: true}
}

// A helper lives for seconds. Taken by a whole-server run, it is queued under a
// name that is gone before the backup starts.
func TestAWholeServerBackupDoesNotTakeAHelper(t *testing.T) {
	listed := []*dockercli.Container{
		helperIn(stateOfARunningContainer, helperAsDockerNamesIt),
		helperIn(stateOfAnExitedContainer, leftoverHelperName),
		operatorsRunningContainer(),
	}
	includeStopped := true

	taken := targetNames(nodeBackupTargets(listed, includeStopped, nil))

	if !slices.Equal(taken, []string{operatorsContainerName}) {
		t.Fatalf("a whole-server backup takes %v, want only %s", taken, operatorsContainerName)
	}
}

func TestAWholeServerScheduleDoesNotSayItCoversAHelper(t *testing.T) {
	for _, helper := range []*dockercli.Container{
		helperIn(stateOfARunningContainer, helperAsDockerNamesIt),
		helperIn(stateOfAnExitedContainer, leftoverHelperName),
	} {
		if covers := scheduleCovers(wholeServerSchedule(), nodeWithAHelper, helper, nil); covers != "" {
			t.Errorf("a whole-server schedule says it backs up the helper %s: %q", helper.Name, covers)
		}
	}
	if covers := scheduleCovers(wholeServerSchedule(), nodeWithAHelper, operatorsRunningContainer(), nil); covers != coveredByNode {
		t.Errorf("a whole-server schedule must still cover a container of the operator's, got %q", covers)
	}
}

func TestTheCoveragePanelDoesNotAskForAHelperToBeProtected(t *testing.T) {
	s := &Server{store: testStore(t), stats: map[string]*nodeStat{}}
	if err := s.store.UpsertNode(&store.Node{ID: nodeWithAHelper, Name: "node-a"}); err != nil {
		t.Fatal(err)
	}
	s.setStat(nodeWithAHelper, &nodeStat{Reachable: true, Containers: asTheCacheHoldsThem(t,
		helperIn(stateOfARunningContainer, helperAsDockerNamesIt),
		operatorsRunningContainer(),
	)})

	coverage, err := s.computeCoverage(time.Now())
	if err != nil {
		t.Fatal(err)
	}

	if len(coverage.Nodes) != 1 {
		t.Fatalf("nodes = %d, want 1", len(coverage.Nodes))
	}
	var unprotected []string
	for _, listed := range coverage.Nodes[0].Unprotected {
		unprotected = append(unprotected, listed.Name)
	}
	if !slices.Equal(unprotected, []string{operatorsContainerName}) {
		t.Errorf("unprotected = %v, want only %s", unprotected, operatorsContainerName)
	}
	if coverage.RunningTotal != 1 {
		t.Errorf("running containers counted = %d, want 1: a helper is not a workload", coverage.RunningTotal)
	}
}
