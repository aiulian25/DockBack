package backup

import (
	"context"
	"fmt"

	"github.com/docker/docker/client"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// materializeVolumeParts makes the parts of volumes that a container mounts and
// its volumes do not hold, so a restore onto a host that lost a volume does not
// end at the daemon's refusal to start anything that mounts a part of it.
//
// inspectBytes is the configuration the restore is working for: the one being
// created, or the one the container has now. The bind sources of the same
// configuration are made by materializeBindSources.
//
// What is made is the folders alone, as root's. A restore of the data gives
// the part its owner and mode back with the rest of what the archive holds.
func (e *Engine) materializeVolumeParts(ctx context.Context, cli *client.Client, b *store.Backup, inspectBytes []byte) error {
	parts := dockercli.ContainerVolumeParts(inspectBytes)
	if len(parts) == 0 {
		return nil
	}
	made, err := dockercli.EnsureVolumeParts(ctx, cli, parts)
	for _, part := range made {
		e.logf(b.ID, "INFO", "Made the part %s of volume %s, which this container mounts at %s — the volume did not hold it, and Docker starts nothing that mounts a part its volume does not hold", part.Subpath, part.Volume, part.Destination)
	}
	if err != nil {
		return fmt.Errorf("a part of a volume that this container mounts is not there and could not be made: %w", err)
	}
	return nil
}

// materializeVolumePartsOf does the same for a container that is on the node,
// as the daemon has it now. A restore asks before it does anything with such a
// container: nothing reads or writes a container whose volume does not hold a
// part it mounts, the helper of the safety snapshot included.
//
// A container that is not there has nothing made, and neither has one the
// daemon does not answer for: the restore asks about its target again, and
// says there what an answer that did not come means.
func (e *Engine) materializeVolumePartsOf(ctx context.Context, cli *client.Client, b *store.Backup, containerID string) error {
	_, described, err := cli.ContainerInspectWithRaw(ctx, containerID, false)
	if err != nil {
		return nil
	}
	return e.materializeVolumeParts(ctx, cli, b, described)
}
