package backup

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/versions"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"

	"dockback/internal/store"
)

// On a daemon: a container that is there and mounts a part its volume does not
// hold. The daemon does not start it, and starts no helper that is given the
// same part. A restore makes the part before it does anything with it.

const (
	apiThatMountsAPartOfAVolume = "1.45"
	nameOfATenantForTheTest     = "dback-part-%d"
	commandOfTheTenant          = "sleep"
	lifeOfTheTenant             = "300"
)

// skipWhereNoPartOfAVolumeIsMounted skips a test on a daemon that takes no part
// of a volume as a mount.
func skipWhereNoPartOfAVolumeIsMounted(ctx context.Context, t *testing.T, cli *client.Client) {
	t.Helper()
	daemon, err := cli.ServerVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if versions.LessThan(daemon.APIVersion, apiThatMountsAPartOfAVolume) {
		t.Skipf("this daemon's API is %s, and a part of a volume is mounted from %s on", daemon.APIVersion, apiThatMountsAPartOfAVolume)
	}
}

// aTenantWhosePartIsMissing makes a volume and a container that mounts a part
// of it that the volume does not hold, and returns the container's id.
func aTenantWhosePartIsMissing(ctx context.Context, t *testing.T, cli *client.Client) string {
	t.Helper()
	skipWhereNoPartOfAVolumeIsMounted(ctx, t, cli)
	name := fmt.Sprintf(nameOfATenantForTheTest, time.Now().UnixNano())
	if _, err := cli.VolumeCreate(ctx, volume.CreateOptions{Name: name}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.VolumeRemove(context.Background(), name, true) })
	created, err := cli.ContainerCreate(ctx,
		&container.Config{Image: redactionTestImage, Cmd: []string{commandOfTheTenant, lifeOfTheTenant}},
		&container.HostConfig{Mounts: []mount.Mount{{
			Type: mount.TypeVolume, Source: name, Target: whereTheTenantKeepsData,
			VolumeOptions: &mount.VolumeOptions{Subpath: partOfTheTenant},
		}}}, nil, nil, name)
	if err != nil {
		t.Skipf("could not create the container (image %s not present?): %v", redactionTestImage, err)
	}
	t.Cleanup(func() {
		_ = cli.ContainerRemove(context.Background(), created.ID, container.RemoveOptions{Force: true})
	})
	return created.ID
}

func TestAContainerOnTheNodeHasItsMissingPartMadeOnce(t *testing.T) {
	cli := redactionClient(t)
	ctx := context.Background()
	tenant := aTenantWhosePartIsMissing(ctx, t, cli)
	if err := cli.ContainerStart(ctx, tenant, container.StartOptions{}); err == nil {
		t.Fatal("the test is void: the daemon started a container that mounts a part its volume does not hold")
	}
	var lines []string
	engine := &Engine{Log: captureLog(&lines)}
	restored := &store.Backup{ID: logOfTheTenantsRestore}

	if err := engine.materializeVolumePartsOf(ctx, cli, restored, tenant); err != nil {
		t.Fatal(err)
	}
	if !saysSomewhere(lines, saidOfAPartThatWasMade) {
		t.Errorf("the log does not say that a part was made: %q", lines)
	}
	if err := cli.ContainerStart(ctx, tenant, container.StartOptions{}); err != nil {
		t.Errorf("the container still does not start: %v", err)
	}

	lines = nil
	if err := engine.materializeVolumePartsOf(ctx, cli, restored, tenant); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 0 {
		t.Errorf("the log says of a part that is there: %q", lines)
	}
}
