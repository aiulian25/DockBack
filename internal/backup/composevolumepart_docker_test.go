package backup

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"

	"dockback/internal/dockercli"
)

// On a daemon, with Docker Compose: a service brought up from the compose file
// rebuilt from a container that mounts a part of a volume is given that part,
// and nothing else of the volume.

const (
	commandThatRunsCompose  = "docker"
	composeIsAsked          = "compose"
	composeSaysItsVersion   = "version"
	composeIsGivenAProject  = "-p"
	composeIsGivenAFile     = "-f"
	composeBringsItUp       = "up"
	composeLeavesItRunning  = "-d"
	composeTakesItDown      = "down"
	listEveryEntry          = "ls"
	listHiddenEntriesToo    = "-A"
	readAFile               = "cat"
	shellThatSeeds          = "sh"
	shellRunsAScript        = "-c"
	nameOfTheSeedScript     = "seed"
	nameOfTheRebuiltProject = "dback-rebuilt-%d"
	nameOfTheRebuiltService = "dback-rebuilt-tenant-%d"
	nameOfTheRebuiltFile    = "docker-compose.yml"
	modeOfTheRebuiltFile    = 0o600
	composeTestTimeout      = 5 * time.Minute
	whereTheSeedIsWritten   = "/whole"
	fileOfEachTenant        = "kept"
	partOfAnotherTenant     = "tenants/two"
	contentOfThePart        = "mine"
	contentBesideThePart    = "theirs"
	seedExitedWell          = 0
	// seedScript fills the volume: the tenant's file in its part, another
	// tenant's in a part beside it, and one at the root named as the tenant's is.
	seedScript = `cd "$1" && mkdir -p "$2" "$3" && echo "$5" > "$2/$4" && echo "$6" > "$3/$4" && echo "$6" > "$4"`
)

// composeOnThisMachine is the command that runs Compose here, or the test is
// skipped.
func composeOnThisMachine(t *testing.T) string {
	t.Helper()
	docker, err := exec.LookPath(commandThatRunsCompose)
	if err != nil {
		t.Skipf("no %s here to run Compose with", commandThatRunsCompose)
	}
	if err := exec.Command(docker, composeIsAsked, composeSaysItsVersion).Run(); err != nil {
		t.Skipf("%s runs no Compose here: %v", docker, err)
	}
	return docker
}

// seededVolume makes the volume two tenants keep their parts in.
func seededVolume(ctx context.Context, t *testing.T, cli *client.Client) string {
	t.Helper()
	name := fmt.Sprintf(nameOfATenantForTheTest, time.Now().UnixNano())
	if _, err := cli.VolumeCreate(ctx, volume.CreateOptions{Name: name}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.VolumeRemove(context.Background(), name, true) })
	seed, err := cli.ContainerCreate(ctx,
		&container.Config{Image: redactionTestImage, Cmd: []string{shellThatSeeds, shellRunsAScript, seedScript, nameOfTheSeedScript,
			whereTheSeedIsWritten, partOfTheTenant, partOfAnotherTenant, fileOfEachTenant, contentOfThePart, contentBesideThePart}},
		&container.HostConfig{Binds: []string{name + ":" + whereTheSeedIsWritten}}, nil, nil, "")
	if err != nil {
		t.Skipf("could not create the container (image %s not present?): %v", redactionTestImage, err)
	}
	defer func() { _ = cli.ContainerRemove(context.Background(), seed.ID, container.RemoveOptions{Force: true}) }()
	if err := cli.ContainerStart(ctx, seed.ID, container.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waited, failed := cli.ContainerWait(ctx, seed.ID, container.WaitConditionNotRunning)
	select {
	case ended := <-waited:
		if ended.StatusCode != seedExitedWell {
			t.Fatalf("the volume was not filled: exit %d", ended.StatusCode)
		}
	case err := <-failed:
		t.Fatal(err)
	}
	return name
}

// tenantOfThePart makes a container that mounts the tenant's part of the
// volume where it keeps its data, and returns its name.
func tenantOfThePart(ctx context.Context, t *testing.T, cli *client.Client, volumeName string) string {
	t.Helper()
	name := fmt.Sprintf(nameOfTheRebuiltService, time.Now().UnixNano())
	_, err := cli.ContainerCreate(ctx,
		&container.Config{Image: redactionTestImage, Cmd: []string{commandOfTheTenant, lifeOfTheTenant}},
		&container.HostConfig{Mounts: []mount.Mount{{
			Type: mount.TypeVolume, Source: volumeName, Target: whereTheTenantKeepsData,
			VolumeOptions: &mount.VolumeOptions{Subpath: partOfTheTenant},
		}}}, nil, nil, name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cli.ContainerRemove(context.Background(), name, container.RemoveOptions{Force: true})
	})
	return name
}

func composeIn(ctx context.Context, t *testing.T, docker, project, file string, words ...string) {
	t.Helper()
	asked := append([]string{composeIsAsked, composeIsGivenAProject, project, composeIsGivenAFile, file}, words...)
	if said, err := exec.CommandContext(ctx, docker, asked...).CombinedOutput(); err != nil {
		t.Fatalf("%s %s: %v\n%s", docker, strings.Join(asked, " "), err, said)
	}
}

func TestComposeGivesTheRebuiltServiceThePartAndNothingElseOfTheVolume(t *testing.T) {
	cli := redactionClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), composeTestTimeout)
	defer cancel()
	docker := composeOnThisMachine(t)
	skipWhereNoPartOfAVolumeIsMounted(ctx, t, cli)
	tenant := tenantOfThePart(ctx, t, cli, seededVolume(ctx, t, cli))
	described, err := cli.ContainerInspect(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, err := composeFromInspect(described, redactionTestImage, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := cli.ContainerRemove(ctx, tenant, container.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), nameOfTheRebuiltFile)
	if err := os.WriteFile(file, rebuilt, modeOfTheRebuiltFile); err != nil {
		t.Fatal(err)
	}
	project := fmt.Sprintf(nameOfTheRebuiltProject, time.Now().UnixNano())
	t.Cleanup(func() {
		ended, cancel := context.WithTimeout(context.Background(), composeTestTimeout)
		defer cancel()
		_ = exec.CommandContext(ended, docker, composeIsAsked, composeIsGivenAProject, project, composeIsGivenAFile, file, composeTakesItDown).Run()
	})
	composeIn(ctx, t, docker, project, file, composeBringsItUp, composeLeavesItRunning)

	listed, err := dockercli.ExecCapture(ctx, cli, tenant, []string{listEveryEntry, listHiddenEntriesToo, whereTheTenantKeepsData})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(listed)); len(got) != 1 || got[0] != fileOfEachTenant {
		t.Errorf("the service brought up from the rebuilt file sees %v at %s, want only %s\n%s", got, whereTheTenantKeepsData, fileOfEachTenant, rebuilt)
	}
	held, err := dockercli.ExecCapture(ctx, cli, tenant, []string{readAFile, path.Join(whereTheTenantKeepsData, fileOfEachTenant)})
	if err != nil || strings.TrimSpace(string(held)) != contentOfThePart {
		t.Errorf("the file the service reads holds %q (%v), want the part's %q", held, err, contentOfThePart)
	}
}
