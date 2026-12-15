package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"

	"dockback/internal/store"
)

// A container may mount a part of a volume. A restore makes a part its volume
// does not hold before it makes or writes anything that mounts it.

const (
	volumeOfTheTenant         = "shared_data"
	partOfTheTenant           = "tenants/one"
	whereTheTenantKeepsData   = "/data"
	logOfTheTenantsRestore    = "restore-of-the-tenant"
	tenantOnTheNode           = "tenant"
	containerThatIsNotThere   = "gone"
	questionsOfOneLook        = 1
	sourceOfTheRestore        = "restore.go"
	saidOfAPartThatWasMade    = "Made the part"
	saidOfAPartThatIsNotThere = "is not there and could not be made"
)

// recordOfAContainerThatMounts is the configuration of a container that was
// created with that one mount.
func recordOfAContainerThatMounts(t *testing.T, asked mount.Mount) []byte {
	t.Helper()
	record, err := json.Marshal(types.ContainerJSON{
		ContainerJSONBase: &types.ContainerJSONBase{HostConfig: &container.HostConfig{Mounts: []mount.Mount{asked}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func volumeOfTheTenantWith(options *mount.VolumeOptions) mount.Mount {
	return mount.Mount{Type: mount.TypeVolume, Source: volumeOfTheTenant, Target: whereTheTenantKeepsData, VolumeOptions: options}
}

// A container that mounts its volumes whole costs a restore nothing here: the
// daemon is not there to be asked.
func TestAContainerThatMountsItsVolumesWholeHasNoPartToMake(t *testing.T) {
	var lines []string
	engine := &Engine{Log: captureLog(&lines)}
	record := recordOfAContainerThatMounts(t, volumeOfTheTenantWith(nil))

	err := engine.materializeVolumeParts(context.Background(), nil, &store.Backup{ID: logOfTheTenantsRestore}, record)

	if err != nil {
		t.Errorf("the step ended with %v", err)
	}
	if len(lines) != 0 {
		t.Errorf("the step said %q", lines)
	}
}

// A restore of a container that is gone asks about it all the same. There is
// nothing to make for it here: the parts of the configuration it is created
// from are made on the way to the create.
func TestAContainerThatIsNotOnTheNodeHasNothingMade(t *testing.T) {
	var lines []string
	engine := &Engine{Log: captureLog(&lines)}
	daemon := &daemonOfTheShop{}

	err := engine.materializeVolumePartsOf(context.Background(), daemon.client(t), &store.Backup{ID: logOfTheTenantsRestore}, containerThatIsNotThere)

	if err != nil {
		t.Errorf("the step ended with %v", err)
	}
	if len(lines) != 0 {
		t.Errorf("the step said %q", lines)
	}
	if asked := daemon.wasAsked(); len(asked) != questionsOfOneLook {
		t.Errorf("the test is void: the daemon was asked %q, and the step looks at the container once", asked)
	}
}

// A container that is there and mounts no part of a volume costs a restore one
// look at it, and no helper.
func TestAContainerOnTheNodeThatMountsNoPartCostsOneLook(t *testing.T) {
	var lines []string
	engine := &Engine{Log: captureLog(&lines)}
	daemon := &daemonOfTheShop{environments: map[string][]string{tenantOnTheNode: nil}}

	err := engine.materializeVolumePartsOf(context.Background(), daemon.client(t), &store.Backup{ID: logOfTheTenantsRestore}, fmt.Sprintf(idOfAContainer, tenantOnTheNode))

	if err != nil {
		t.Errorf("the step ended with %v", err)
	}
	if len(lines) != 0 {
		t.Errorf("the step said %q", lines)
	}
	if asked := daemon.wasAsked(); len(asked) != questionsOfOneLook {
		t.Errorf("the daemon was asked %q, and one look at the container is all the step needs", asked)
	}
}

// The stand-in daemon has no image for a helper and makes none, so the part
// cannot be made. The restore is told so in words that say what is missing,
// and the log does not claim a part was made.
func TestAPartThatCannotBeMadeEndsTheStepWithWhatIsMissing(t *testing.T) {
	var lines []string
	engine := &Engine{Log: captureLog(&lines)}
	daemon := &daemonOfTheShop{}
	record := recordOfAContainerThatMounts(t, volumeOfTheTenantWith(&mount.VolumeOptions{Subpath: partOfTheTenant}))

	err := engine.materializeVolumeParts(context.Background(), daemon.client(t), &store.Backup{ID: logOfTheTenantsRestore}, record)

	if err == nil || !strings.Contains(err.Error(), saidOfAPartThatIsNotThere) {
		t.Errorf("the step ended with %v, want an error that says a part is not there", err)
	}
	if len(daemon.wasAsked()) == 0 {
		t.Error("the test is void: the daemon was asked nothing")
	}
	if saysSomewhere(lines, saidOfAPartThatWasMade) {
		t.Errorf("the log says a part was made: %q", lines)
	}
}

// stepsOfARestoreAroundAPart is, in the order a restore takes them, each step
// that makes a part and the step that first mounts it.
var stepsOfARestoreAroundAPart = []struct{ what, written string }{
	{"the parts of the container that is there are made", "e.materializeVolumePartsOf(ctx, cli, b, opts.TargetID)"},
	{"the safety snapshot reads that container", "sid, serr := e.Run(ctx, snapNode, Options{"},
	{"the parts of the configuration being created are made", "e.materializeVolumeParts(ctx, cli, b, inspectBytes)"},
	{"the container is created", "dockercli.RecreateContainer("},
}

// A restore is too long a road to walk without a daemon, so the order of these
// steps is read from its source. Made after the step that mounts it, a part is
// made too late: the daemon has refused the helper or the container by then.
func TestARestoreMakesAPartBeforeTheStepThatMountsIt(t *testing.T) {
	source, err := os.ReadFile(sourceOfTheRestore)
	if err != nil {
		t.Fatal(err)
	}
	rest := string(source)
	for _, step := range stepsOfARestoreAroundAPart {
		if strings.Count(string(source), step.written) != 1 {
			t.Fatalf("%s: the restore writes %q %d times, and this test reads the one", step.what, step.written, strings.Count(string(source), step.written))
		}
		_, after, found := strings.Cut(rest, step.written)
		if !found {
			t.Fatalf("%s: that step does not come after the one before it", step.what)
		}
		rest = after
	}
}
