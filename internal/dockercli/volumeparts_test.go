package dockercli

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
)

// The part of a volume a container mounts: what a restore reads of it from the
// container's record, and what the helper that makes it is given.

const (
	volumeMountedWhole       = "whole_volume"
	whereTheWholeOneLies     = "/whole"
	whereAVolumeWithoutLies  = "/bare"
	whereANamelessVolumeLies = "/nameless"
	partThatLeavesTheVolume  = "../outside"
	recordThatIsNoRecord     = "{"
	recordWithoutSettings    = "{}"
)

// recordThatMounts is the saved record of a container that was created with
// those mounts.
func recordThatMounts(t *testing.T, mounts ...mount.Mount) []byte {
	t.Helper()
	record, err := json.Marshal(types.ContainerJSON{
		ContainerJSONBase: &types.ContainerJSONBase{ID: idOfTheTarget, HostConfig: &container.HostConfig{Mounts: mounts}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func thePartOfTheTarget() VolumePart {
	return VolumePart{Volume: volumeOfTheTarget, Subpath: partOfTheVolume, Destination: whereItsVolumeLies}
}

func TestThePartsOfVolumesAContainerMountsAreReadFromItsRecord(t *testing.T) {
	record := recordThatMounts(t,
		mount.Mount{Type: mount.TypeVolume, Source: volumeOfTheTarget, Target: whereItsVolumeLies, VolumeOptions: &mount.VolumeOptions{Subpath: partOfTheVolume}},
		mount.Mount{Type: mount.TypeVolume, Source: volumeMountedWhole, Target: whereTheWholeOneLies, VolumeOptions: &mount.VolumeOptions{}},
		mount.Mount{Type: mount.TypeVolume, Source: volumeMountedWhole, Target: whereAVolumeWithoutLies},
		mount.Mount{Type: mount.TypeVolume, Target: whereANamelessVolumeLies, VolumeOptions: &mount.VolumeOptions{Subpath: partOfTheVolume}},
		mount.Mount{Type: mount.TypeBind, Source: folderOfTheTarget, Target: whereItsFolderLies},
	)
	want := []VolumePart{thePartOfTheTarget()}
	if got := ContainerVolumeParts(record); !slices.Equal(got, want) {
		t.Errorf("the parts read are %+v, want %+v", got, want)
	}
}

func TestARecordThatNamesNoPartHasNone(t *testing.T) {
	records := map[string][]byte{
		"what is no record":                         []byte(recordThatIsNoRecord),
		"a record without the container's settings": []byte(recordWithoutSettings),
		"a container that mounts its volume whole":  recordThatMounts(t, mount.Mount{Type: mount.TypeVolume, Source: volumeOfTheTarget, Target: whereItsVolumeLies}),
	}
	for what, record := range records {
		if got := ContainerVolumeParts(record); len(got) != 0 {
			t.Errorf("%s: the parts read are %+v", what, got)
		}
	}
}

// A compose file rebuilt from the container holds the part as the container
// does, and so has to know it.
func TestAPartIsReadWithWhetherNothingIsToBeCopiedIntoIt(t *testing.T) {
	record := recordThatMounts(t, mount.Mount{
		Type: mount.TypeVolume, Source: volumeOfTheTarget, Target: whereItsVolumeLies,
		VolumeOptions: &mount.VolumeOptions{Subpath: partOfTheVolume, NoCopy: true},
	})
	want := thePartOfTheTarget()
	want.NoCopy = true
	if got := ContainerVolumeParts(record); !slices.Equal(got, []VolumePart{want}) {
		t.Errorf("the parts read are %+v, want %+v", got, []VolumePart{want})
	}
}

func TestSettingsThatAreNotThereMountNoPart(t *testing.T) {
	if got := VolumePartsMountedBy(nil); len(got) != 0 {
		t.Errorf("the parts read are %+v", got)
	}
}

func TestAPartIsMadeOneFolderAtATime(t *testing.T) {
	folders := map[string][]string{
		partOfTheVolume:      {"tenants", "one"},
		"one":                {"one"},
		"tenants//one/":      {"tenants", "one"},
		"tenants/./one":      {"tenants", "one"},
		"tenants/two/../one": {"tenants", "one"},
	}
	for subpath, want := range folders {
		got, err := foldersOfAPart(subpath)
		if err != nil {
			t.Errorf("%q is refused: %v", subpath, err)
			continue
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q is made as %v, want %v", subpath, got, want)
		}
	}
}

func TestAPartThatIsNoPathInsideAVolumeIsRefused(t *testing.T) {
	for _, subpath := range []string{"", ".", "/tenants/one", "..", partThatLeavesTheVolume, "tenants/../../outside"} {
		if folders, err := foldersOfAPart(subpath); err == nil {
			t.Errorf("%q is taken for the folders %v", subpath, folders)
		}
	}
}

// The helper that makes a part is given that part's volume, whole and at a
// place of its own, and nothing of the container it works for: neither its
// other mounts nor a network.
func TestTheHelperThatMakesAPartIsGivenItsVolumeAlone(t *testing.T) {
	daemon := aDaemonThatHolds(t, aTargetThatMounts())
	var made []VolumePart
	var err error
	asked := daemon.askedDuring(func() {
		made, err = EnsureVolumeParts(context.Background(), daemon.client, []VolumePart{thePartOfTheTarget()})
	})
	if len(asked) != 1 {
		t.Fatalf("%d helpers were asked for, and one makes a part", len(asked))
	}
	helper := asked[0]
	if !carriesSidecarLabel(helper.Labels) {
		t.Errorf("the helper carries the labels %v, and not the mark of a helper", helper.Labels)
	}
	hostConfig := helper.HostConfig
	if len(hostConfig.Binds) != 0 || len(hostConfig.VolumesFrom) != 0 || len(hostConfig.Mounts) != 1 {
		t.Fatalf("the helper is given %v, %v and %+v, want one volume", hostConfig.Binds, hostConfig.VolumesFrom, hostConfig.Mounts)
	}
	volume := hostConfig.Mounts[0]
	if volume.Type != mount.TypeVolume || volume.Source != volumeOfTheTarget || volume.Target != volumePartMount || volume.ReadOnly {
		t.Errorf("the volume is given as %+v", volume)
	}
	if volume.VolumeOptions == nil || !volume.VolumeOptions.NoCopy || volume.VolumeOptions.Subpath != "" {
		t.Errorf("the volume is given with %+v, want the whole of it and nothing copied into it", volume.VolumeOptions)
	}
	if hostConfig.NetworkMode != helperNetwork {
		t.Errorf("the helper has the network %q", hostConfig.NetworkMode)
	}
	if err == nil || !strings.Contains(err.Error(), partOfTheVolume) || !strings.Contains(err.Error(), volumeOfTheTarget) {
		t.Errorf("the error of a helper the daemon refuses is %v, want one that names the part and its volume", err)
	}
	if len(made) != 0 {
		t.Errorf("made %+v without a helper", made)
	}
}

func TestAPartThatLeavesTheVolumeIsRefusedBeforeAHelperIsMade(t *testing.T) {
	daemon := aDaemonThatHolds(t, aTargetThatMounts())
	outside := VolumePart{Volume: volumeOfTheTarget, Subpath: partThatLeavesTheVolume, Destination: whereItsVolumeLies}
	var err error
	asked := daemon.askedDuring(func() {
		_, err = EnsureVolumeParts(context.Background(), daemon.client, []VolumePart{outside})
	})
	if err == nil {
		t.Error("a part that leaves its volume was taken")
	}
	if len(asked) != 0 {
		t.Errorf("a helper was asked for all the same: %+v", asked)
	}
}

// A container that mounts no part of a volume costs no helper and no question
// to the daemon: the client is not there to be asked.
func TestNoPartToMakeAsksTheDaemonNothing(t *testing.T) {
	made, err := EnsureVolumeParts(context.Background(), nil, nil)
	if err != nil || len(made) != 0 {
		t.Errorf("made %+v, with the error %v", made, err)
	}
}
