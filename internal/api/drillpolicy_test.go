package api

import (
	"slices"
	"testing"

	"dockback/internal/backup"
	"dockback/internal/dockercli"
	"dockback/internal/store"
)

const (
	nameAnEarlierDrillTook       = "dockback-drill-0123456789ab"
	nameThatOnlyBeginsLikeADrill = "dockback-drill-sergeant"
	folderTheOwnerBacksUp        = "/data"
	folderTheOwnerLeavesOut      = "/cache"
	labelThatProtects            = "dockback.enable"
	labelNamingTheSchedule       = "dockback.schedule"
	labelOfRetention             = "dockback.retention"
	labelOfPauseMode             = "dockback.pause-mode"
	labelLeavingAMountOut        = "dockback.mounts.exclude"
)

// listedWithTheOwnersLabels is a container as a refresh lists it, with a full
// backup policy declared in its labels. A drill's throwaway container was listed
// like this while it ran: under its own name, with every label of the container
// it stood for. A build from before the helper mark listed it with no mark.
func listedWithTheOwnersLabels(name string) *dockercli.Container {
	return &dockercli.Container{
		ID: name + "-id", Name: name, State: stateOfARunningContainer,
		Labels: map[string]string{
			labelThatProtects:      "true",
			labelNamingTheSchedule: scheduleTestID,
			labelOfRetention:       "daily:7",
			labelOfPauseMode:       backup.PauseStop,
			labelLeavingAMountOut:  folderTheOwnerLeavesOut,
		},
		Mounts: []dockercli.Mount{
			{Type: "volume", Name: "data", Destination: folderTheOwnerBacksUp, RW: true},
			{Type: "volume", Name: "cache", Destination: folderTheOwnerLeavesOut, RW: true},
		},
	}
}

func theOperatorsContainerAsListed() *dockercli.Container {
	return &dockercli.Container{ID: webContainer.id, Name: webContainer.name, State: webContainer.state}
}

// policyHeld is every piece of backup policy the catalog holds under one
// container name on the first node. The zero value is a name nothing is held
// under.
type policyHeld struct {
	scheduled      bool
	retention      bool
	pauseMode      string
	mountSelection string
	record         string
	missingSince   string
}

func (f *scheduleFleet) setting(key string) string {
	f.t.Helper()
	value, err := f.store.GetSetting(key, "")
	if err != nil {
		f.t.Fatal(err)
	}
	return value
}

func (f *scheduleFleet) policyHeldUnder(name string) policyHeld {
	f.t.Helper()
	_, retention := f.store.GetPolicyOverride(store.ContainerScope(scheduleNodeOne, name))
	return policyHeld{
		scheduled:      slices.ContainsFunc(f.savedTargets(), func(target ScheduleTarget) bool { return target.ContainerName == name }),
		retention:      retention,
		pauseMode:      f.setting(backup.PauseModeKey(scheduleNodeOne, name)),
		mountSelection: f.setting(backup.MountSelectionKey(scheduleNodeOne, name)),
		record:         f.setting(labelMarkerKey(scheduleNodeOne, name)),
		missingSince:   f.missingSince(name),
	}
}

func (f *scheduleFleet) runTheSavedSchedule(s *Server) {
	f.t.Helper()
	saved, err := f.store.GetSchedule(scheduleTestID)
	if err != nil {
		f.t.Fatal(err)
	}
	s.runScheduleTargets(scheduleFromRow(saved))
}

// aFleetWithTheOperatorsSchedule is one node that lists the operator's container,
// and a schedule that backs it up.
func aFleetWithTheOperatorsSchedule(t *testing.T) *scheduleFleet {
	t.Helper()
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne, ContainerName: webContainer.name})
	return f
}

// leaveADrillsPolicyBehind is what an earlier build did during a drill and after
// it: one refresh lists the drill's container, the next does not, and then the
// schedule runs. It fails the test unless every piece of the policy is still
// held, which is the fault itself.
func (f *scheduleFleet) leaveADrillsPolicyBehind(name string) {
	f.t.Helper()
	earlierBuild := f.start()
	earlierBuild.applyLabelPolicies(scheduleNodeOne, []*dockercli.Container{theOperatorsContainerAsListed(), listedWithTheOwnersLabels(name)})
	earlierBuild.applyLabelPolicies(scheduleNodeOne, []*dockercli.Container{theOperatorsContainerAsListed()})
	f.runTheSavedSchedule(earlierBuild)

	left := f.policyHeldUnder(name)
	everyPieceIsLeft := left.scheduled && left.retention && left.pauseMode != "" && left.mountSelection != "" && left.record != "" && left.missingSince != ""
	if !everyPieceIsLeft {
		f.t.Fatalf("fixture: a drill's container that is gone should leave its whole policy behind, and left %+v", left)
	}
}

// Until a drill's container stopped carrying the labels of the container it
// stands for, a refresh that listed it gave it the owner's policy under its own
// name. The container was removed seconds later and the policy stayed, because
// labels are only taken back from a container that is listed without them.
func TestPolicyLeftUnderADrillsNameIsTakenBackAtTheNextStart(t *testing.T) {
	f := aFleetWithTheOperatorsSchedule(t)
	f.leaveADrillsPolicyBehind(nameAnEarlierDrillTook)

	f.start().undoPolicyLeftByDrills()

	if held := f.policyHeldUnder(nameAnEarlierDrillTook); held != (policyHeld{}) {
		t.Errorf("policy is still held under the drill's name: %+v", held)
	}
	if left := f.savedTargets(); len(left) != 1 || left[0].ContainerName != webContainer.name {
		t.Errorf("the schedule keeps the operator's target and nothing else, and has %+v", left)
	}
}

// A schedule warns about a target that is gone at every run, and raises an
// alert. Once the drill's place in it is taken back, a run finds nothing missing.
func TestAScheduleRunFindsNothingMissingOnceADrillsPolicyIsTakenBack(t *testing.T) {
	f := aFleetWithTheOperatorsSchedule(t)
	f.leaveADrillsPolicyBehind(nameAnEarlierDrillTook)
	thisStart := f.start()

	thisStart.undoPolicyLeftByDrills()
	f.runTheSavedSchedule(thisStart)

	if since := f.missingSince(nameAnEarlierDrillTook); since != "" {
		t.Errorf("the run still finds the drill's container missing, since %s", since)
	}
}

// The operator's own policy is not a drill's: neither what the labels of a
// container of theirs declared, nor what is held under a name that only begins
// the way a drill's does.
func TestOnlyPolicyUnderADrillsNameIsTakenBack(t *testing.T) {
	for _, name := range []string{webContainer.name, nameThatOnlyBeginsLikeADrill} {
		t.Run(name, func(t *testing.T) {
			f := aFleetWithTheOperatorsSchedule(t)
			f.start().applyLabelPolicies(scheduleNodeOne, []*dockercli.Container{listedWithTheOwnersLabels(name)})
			declared := f.policyHeldUnder(name)
			if !declared.scheduled || declared.record == "" {
				t.Fatalf("fixture: the labels should have given %s a policy, and gave %+v", name, declared)
			}

			f.start().undoPolicyLeftByDrills()

			if held := f.policyHeldUnder(name); held != declared {
				t.Errorf("the operator's own policy was changed: %+v, and was %+v", held, declared)
			}
		})
	}
}

// A drill's container that an earlier build left running still carries the
// labels it was created with. It is DockBack's own, so it declares no policy:
// nothing is given to it, and what an earlier build gave it is taken back.
func TestAContainerDockBackMadeIsGivenNoLabelPolicy(t *testing.T) {
	leftRunning := func() *dockercli.Container {
		survivor := listedWithTheOwnersLabels(nameAnEarlierDrillTook)
		survivor.Helper = true
		return survivor
	}

	t.Run("nothing is given to it", func(t *testing.T) {
		f := aFleetWithTheOperatorsSchedule(t)

		f.start().applyLabelPolicies(scheduleNodeOne, []*dockercli.Container{leftRunning()})

		if held := f.policyHeldUnder(nameAnEarlierDrillTook); held != (policyHeld{}) {
			t.Errorf("a container DockBack made was given a policy: %+v", held)
		}
	})

	t.Run("what an earlier build gave it is taken back", func(t *testing.T) {
		f := aFleetWithTheOperatorsSchedule(t)
		f.start().applyLabelPolicies(scheduleNodeOne, []*dockercli.Container{listedWithTheOwnersLabels(nameAnEarlierDrillTook)})
		if given := f.policyHeldUnder(nameAnEarlierDrillTook); !given.scheduled {
			t.Fatalf("fixture: an earlier build should have given the drill's container a policy, and gave %+v", given)
		}

		f.start().applyLabelPolicies(scheduleNodeOne, []*dockercli.Container{leftRunning()})

		if held := f.policyHeldUnder(nameAnEarlierDrillTook); held != (policyHeld{}) {
			t.Errorf("the policy an earlier build gave is still held: %+v", held)
		}
	})
}
