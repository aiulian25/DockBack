package backup

import (
	"reflect"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	yaml "go.yaml.in/yaml/v3"
)

// A container that mounts a part of a volume: the compose file rebuilt from it
// mounts that part, held as the container holds it. The short syntax names the
// whole volume, and a service brought up from it was given every part of the
// volume and its root.

const (
	nameOfTheTenant         = "tenant"
	nameTheDaemonGivesIt    = "/" + nameOfTheTenant
	imageOfTheTenant        = "alpine:3.20"
	folderTheTenantReads    = "/srv/config"
	whereTheTenantReadsIt   = "/config"
	volumeTheTenantHasWhole = "web_cache"
	whereItHasItWhole       = "/cache"
	destinationAsAsked      = whereTheTenantKeepsData + "/"
	partWithADollar         = "tenants/$one"

	// The part as Compose's long syntax says it, written apart from the code
	// that writes it.
	thePartAsComposeSaysIt = `
type: volume
source: ` + volumeOfTheTenant + `
target: ` + whereTheTenantKeepsData + `
volume:
  subpath: ` + partOfTheTenant
	thePartReadOnlyWithNothingCopied = `
type: volume
source: ` + volumeOfTheTenant + `
target: ` + whereTheTenantKeepsData + `
read_only: true
volume:
  nocopy: true
  subpath: ` + partOfTheTenant
	thePartWithItsDollarKept = `
type: volume
source: ` + volumeOfTheTenant + `
target: ` + whereTheTenantKeepsData + `
volume:
  subpath: tenants/$$one`
	theBindAsBefore        = folderTheTenantReads + ":" + whereTheTenantReadsIt + ":ro"
	theWholeVolumeAsBefore = volumeTheTenantHasWhole + ":" + whereItHasItWhole
)

// aTenantThatMountsAPart is the inspect of a container created to mount that
// part of the tenant's volume at destination, beside the other mounts given.
func aTenantThatMountsAPart(destination string, options *mount.VolumeOptions, writable bool, others ...types.MountPoint) types.ContainerJSON {
	asked := volumeOfTheTenantWith(options)
	asked.Target = destination
	part := types.MountPoint{Type: mount.TypeVolume, Name: volumeOfTheTenant, Destination: whereTheTenantKeepsData, RW: writable}
	return types.ContainerJSON{
		ContainerJSONBase: &types.ContainerJSONBase{
			Name:       nameTheDaemonGivesIt,
			HostConfig: &container.HostConfig{Mounts: []mount.Mount{asked}},
		},
		Config: &container.Config{Image: imageOfTheTenant},
		Mounts: append(others, part),
	}
}

// mountsOfTheRebuiltService is what a compose file lists under the tenant's
// service.
func mountsOfTheRebuiltService(t *testing.T, rebuilt []byte) []any {
	t.Helper()
	var doc struct {
		Services map[string]struct {
			Volumes []any `yaml:"volumes"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(rebuilt, &doc); err != nil {
		t.Fatalf("the rebuilt file is not YAML: %v\n%s", err, rebuilt)
	}
	return doc.Services[nameOfTheTenant].Volumes
}

// rebuiltFrom is the compose file rebuilt from the container.
func rebuiltFrom(t *testing.T, insp types.ContainerJSON) []byte {
	t.Helper()
	rebuilt, err := composeFromInspect(insp, imageOfTheTenant, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return rebuilt
}

// asComposeSaysIt reads one mount written in Compose's long syntax.
func asComposeSaysIt(t *testing.T, said string) any {
	t.Helper()
	var entry any
	if err := yaml.Unmarshal([]byte(said), &entry); err != nil {
		t.Fatal(err)
	}
	return entry
}

func theServiceMounts(t *testing.T, rebuilt []byte, want ...any) {
	t.Helper()
	if got := mountsOfTheRebuiltService(t, rebuilt); !reflect.DeepEqual(got, want) {
		t.Errorf("the service mounts %#v, want %#v\n%s", got, want, rebuilt)
	}
}

func TestARebuiltServiceMountsAPartOfAVolumeAsThatPart(t *testing.T) {
	tenant := aTenantThatMountsAPart(whereTheTenantKeepsData, &mount.VolumeOptions{Subpath: partOfTheTenant}, true)
	theServiceMounts(t, rebuiltFrom(t, tenant), asComposeSaysIt(t, thePartAsComposeSaysIt))
}

func TestARebuiltServiceHoldsAPartAsItsContainerHeldIt(t *testing.T) {
	tenant := aTenantThatMountsAPart(whereTheTenantKeepsData, &mount.VolumeOptions{Subpath: partOfTheTenant, NoCopy: true}, false)
	theServiceMounts(t, rebuiltFrom(t, tenant), asComposeSaysIt(t, thePartReadOnlyWithNothingCopied))
}

// The settings say where a container mounts a part as they were asked, and the
// daemon's list of mounts says it cleaned.
func TestAPartIsFoundWhereverItsDestinationWasAskedWithASlash(t *testing.T) {
	tenant := aTenantThatMountsAPart(destinationAsAsked, &mount.VolumeOptions{Subpath: partOfTheTenant}, true)
	theServiceMounts(t, rebuiltFrom(t, tenant), asComposeSaysIt(t, thePartAsComposeSaysIt))
}

func TestEveryOtherMountOfARebuiltServiceIsWrittenAsBefore(t *testing.T) {
	tenant := aTenantThatMountsAPart(whereTheTenantKeepsData, &mount.VolumeOptions{Subpath: partOfTheTenant}, true,
		types.MountPoint{Type: mount.TypeVolume, Name: volumeTheTenantHasWhole, Destination: whereItHasItWhole, RW: true},
		types.MountPoint{Type: mount.TypeBind, Source: folderTheTenantReads, Destination: whereTheTenantReadsIt},
	)
	theServiceMounts(t, rebuiltFrom(t, tenant), theBindAsBefore, asComposeSaysIt(t, thePartAsComposeSaysIt), theWholeVolumeAsBefore)
}

// Compose reads `$` in a value as the start of a variable, a part's name too.
func TestADollarInAPartIsWrittenForComposeToReadAsItIs(t *testing.T) {
	tenant := aTenantThatMountsAPart(whereTheTenantKeepsData, &mount.VolumeOptions{Subpath: partWithADollar}, true)
	theServiceMounts(t, rebuiltFrom(t, tenant), asComposeSaysIt(t, thePartWithItsDollarKept))
}

// A stack's file is the files of its services merged into one.
func TestAPartIsStillThatPartInAStacksMergedFile(t *testing.T) {
	tenant := aTenantThatMountsAPart(whereTheTenantKeepsData, &mount.VolumeOptions{Subpath: partOfTheTenant}, true)
	merged, _, err := mergeComposeDocs([][]byte{rebuiltFrom(t, tenant)})
	if err != nil {
		t.Fatal(err)
	}
	theServiceMounts(t, merged, asComposeSaysIt(t, thePartAsComposeSaysIt))
}
