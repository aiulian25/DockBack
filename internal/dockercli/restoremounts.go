package dockercli

import (
	"context"
	"fmt"
	"path"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
)

// A restore sidecar is given the target container's own mounts — the same
// sources at the same destinations — with every one of them writable
// (heldWritable), and without the ones no helper is given (helpermounts.go).
//
// A restore has to write where the container itself only reads: a secrets file
// or a script bound :ro is part of what is being restored. `--volumes-from`
// keeps each mount's mode, and its `:rw` suffix does NOT lift a read-only bind
// (tested against Docker), which is how restores of a stack with a read-only
// secrets file failed half-way. The container is untouched and keeps its own
// read-only mounts.
//
// A volume the container mounts a part of is given as that part. The members of
// a restore's archive, and every path a helper that writes is asked about, are
// named as the container has them. With the whole volume at that place they
// landed at the volume's root, where the container does not look, and a helper
// that removes a path or changes an owner reached what other containers keep in
// the same volume.

// restoreMountRoots lists where the mounts a restore sidecar is given sit
// inside it: the paths a restore's archive is written under.
func restoreMountRoots(points []types.MountPoint) []string {
	var roots []string
	for _, point := range points {
		if helperSource(point) == "" {
			continue
		}
		roots = append(roots, path.Clean(point.Destination))
	}
	return roots
}

// restoreHostConfig returns the HostConfig for a sidecar that WRITES into the
// target's mounts. Sidecars that only read go through readerHostConfig.
func restoreHostConfig(ctx context.Context, c *client.Client, targetID string) (*container.HostConfig, error) {
	hostConfig, _, err := restoreHostConfigAndRoots(ctx, c, targetID)
	return hostConfig, err
}

// restoreHostConfigAndRoots is restoreHostConfig together with the roots of the
// mounts it attaches, for the one sidecar that has to know where they are.
func restoreHostConfigAndRoots(ctx context.Context, c *client.Client, targetID string) (*container.HostConfig, []string, error) {
	info, err := c.ContainerInspect(ctx, targetID)
	if err != nil {
		return nil, nil, fmt.Errorf("reading the target's mounts for the restore sidecar: %w", err)
	}
	if info.ContainerJSONBase == nil {
		return nil, nil, errTargetNotDescribed
	}
	binds, mounts := heldWritable.mountsGiven(info.Mounts, volumeSubpaths(info.HostConfig))
	hostConfig := confineHelper(&container.HostConfig{Binds: binds, Mounts: mounts})
	return hostConfig, restoreMountRoots(info.Mounts), nil
}
