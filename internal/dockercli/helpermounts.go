package dockercli

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
)

// What a helper is given of the container it works for.
//
// A helper reads or writes a container's data through the container's own
// mounts. A container that drives Docker mounts the daemon's socket, and one
// that watches the host mounts its root. A helper given every mount of such a
// container holds the daemon and the host, and no backup holds either. So a
// mount whose source is the daemon's socket, or a folder it lies in, is given
// to no helper (ReachesDaemonSocket).
//
// A helper that reads is attached with --volumes-from, as it always was, when
// the container has no such mount. --volumes-from gives every mount or none,
// so for a container that has one the helper is given each of the other mounts
// by itself: the same sources at the same destinations. A helper that writes
// has always been given them that way (restoremounts.go).
//
// A container may mount a part of a volume and not the whole. Every helper is
// given that part where the container has it, as --volumes-from gives it. The
// paths a helper works on are the container's own, so the whole volume at that
// place would hold them somewhere else.

const (
	mountModeWritable = "rw"
	mountModeReadOnly = "ro"
	// mountModeNoCopy keeps the daemon from filling a volume that is empty with
	// the files the helper's image has at the same destination. It does that
	// for a volume a container is given by name, and never did for one given
	// with --volumes-from.
	mountModeNoCopy = "nocopy"
	// volumesFromReadOnly ends a --volumes-from reference whose mounts are all
	// to be read-only.
	volumesFromReadOnly = ":ro"
	// pathSeparatorOfBinds parts source, destination and mode in the classic -v
	// form, which therefore cannot say a path that holds one.
	pathSeparatorOfBinds = ":"
)

// errTargetNotDescribed is a daemon that answered for a container without its
// identity and settings: what that container mounts is then not known.
var errTargetNotDescribed = errors.New("the daemon described the target without its settings, so what it mounts is not known")

// mountsHeld is how a helper holds the mounts it is given.
type mountsHeld int

const (
	// heldWritable is every mount writable: a restore writes where the
	// container itself only reads.
	heldWritable mountsHeld = iota
	// heldReadOnly is every mount read-only.
	heldReadOnly
	// heldAsTheContainerHoldsThem is each mount writable or read-only as the
	// container has it.
	heldAsTheContainerHoldsThem
)

// writes reports whether the helper may write to one of the target's mounts.
func (held mountsHeld) writes(point types.MountPoint) bool {
	switch held {
	case heldWritable:
		return true
	case heldAsTheContainerHoldsThem:
		return point.RW
	}
	return false
}

// givesByItsNameAlone reports whether the helper is given a volume by its name
// and nothing more said. That is how a restore's helper has always been given a
// volume the container mounts whole, and it is left as it is. Every other
// volume is given the way --volumes-from gives it: the part of it the container
// mounts, and nothing copied into it.
func (held mountsHeld) givesByItsNameAlone(subpath string) bool {
	return held == heldWritable && subpath == ""
}

// volumesFromSuffix ends the --volumes-from reference of a helper that holds
// the mounts this way.
func (held mountsHeld) volumesFromSuffix() string {
	if held == heldReadOnly {
		return volumesFromReadOnly
	}
	return ""
}

// withheldFromHelpers reports whether one of the target's mounts is given to
// no helper: a bind of the daemon's socket, or of a folder it lies in.
func withheldFromHelpers(point types.MountPoint) bool {
	return point.Type == mount.TypeBind && ReachesDaemonSocket(point.Source)
}

// WithheldMounts returns the mounts of a container that no helper is given.
func WithheldMounts(points []types.MountPoint) []types.MountPoint {
	var withheld []types.MountPoint
	for _, point := range points {
		if !withheldFromHelpers(point) {
			continue
		}
		withheld = append(withheld, point)
	}
	return withheld
}

// withheldDestinations asks the daemon where a container mounts what no helper
// is given. A read that goes through the daemon's own archive of the container,
// and not through a helper, leaves those places out itself.
func withheldDestinations(ctx context.Context, c *client.Client, targetID string) ([]string, error) {
	target, err := c.ContainerInspect(ctx, targetID)
	if err != nil {
		return nil, fmt.Errorf("reading the target's mounts for an archive: %w", err)
	}
	if target.ContainerJSONBase == nil {
		return nil, errTargetNotDescribed
	}
	var destinations []string
	for _, point := range WithheldMounts(target.Mounts) {
		destinations = append(destinations, point.Destination)
	}
	return destinations, nil
}

// helperSource names what a helper mounts for one of the target's mount
// points: a bind's host path, a volume's name. Empty for a point the helper is
// not given. tmpfs and other kinds hold nothing a backup keeps and are left
// out.
func helperSource(point types.MountPoint) string {
	if point.Destination == "" || withheldFromHelpers(point) {
		return ""
	}
	switch point.Type {
	case mount.TypeBind:
		return point.Source
	case mount.TypeVolume:
		return point.Name
	}
	return ""
}

// givenAs returns one of the target's mounts as the helper is given it. subpath
// is the part of a volume the target mounts, and empty for the whole of it.
func (held mountsHeld) givenAs(point types.MountPoint, source, subpath string) mount.Mount {
	given := mount.Mount{Type: point.Type, Source: source, Target: point.Destination, ReadOnly: !held.writes(point)}
	if point.Type != mount.TypeVolume || held.givesByItsNameAlone(subpath) {
		return given
	}
	given.VolumeOptions = &mount.VolumeOptions{NoCopy: true, Subpath: subpath}
	return given
}

// saidAsBind reports whether the classic -v form can say a mount: neither path
// holds its separator, and a volume is mounted whole.
func saidAsBind(given mount.Mount) bool {
	if strings.Contains(given.Source, pathSeparatorOfBinds) || strings.Contains(given.Target, pathSeparatorOfBinds) {
		return false
	}
	return given.VolumeOptions == nil || given.VolumeOptions.Subpath == ""
}

// bindMode is the mode a mount has in the classic -v form.
func bindMode(given mount.Mount) string {
	mode := mountModeWritable
	if given.ReadOnly {
		mode = mountModeReadOnly
	}
	if given.VolumeOptions != nil && given.VolumeOptions.NoCopy {
		mode += "," + mountModeNoCopy
	}
	return mode
}

// mountsGiven gives a helper the target's own mounts, the same sources at the
// same destinations, held as asked, and without the ones no helper is given.
// subpaths says, by destination, which part of a volume the target mounts.
//
// Mounts are expressed in the classic -v form where possible, because that
// form recreates a missing bind source the way --volumes-from did, and a
// missing source is exactly the disaster-recovery case. A path that holds a
// colon, and a part of a volume, cannot be written in that form, so they go
// through the mount API instead.
func (held mountsHeld) mountsGiven(points []types.MountPoint, subpaths map[string]string) (binds []string, mounts []mount.Mount) {
	for _, point := range points {
		source := helperSource(point)
		if source == "" {
			continue
		}
		given := held.givenAs(point, source, subpaths[path.Clean(point.Destination)])
		if !saidAsBind(given) {
			mounts = append(mounts, given)
			continue
		}
		binds = append(binds, strings.Join([]string{given.Source, given.Target, bindMode(given)}, pathSeparatorOfBinds))
	}
	return binds, mounts
}

// mountsPartOfAVolume reports whether a mount the target was created with is
// of a part of a volume, and not the whole of it.
func mountsPartOfAVolume(asked mount.Mount) bool {
	return asked.Type == mount.TypeVolume && asked.VolumeOptions != nil && asked.VolumeOptions.Subpath != ""
}

// volumeSubpaths returns, by destination, the part of a volume the target
// mounts wherever it mounts less than the whole. The daemon's list of a
// container's mount points does not say it, and the settings the container was
// created with do.
func volumeSubpaths(hostConfig *container.HostConfig) map[string]string {
	subpaths := map[string]string{}
	if hostConfig == nil {
		return subpaths
	}
	for _, asked := range hostConfig.Mounts {
		if !mountsPartOfAVolume(asked) {
			continue
		}
		subpaths[path.Clean(asked.Target)] = asked.VolumeOptions.Subpath
	}
	return subpaths
}

// attached gives a helper the target's mounts: with --volumes-from when every
// one of them may be given, and each of the others by itself when one may not.
// The reference is the target's id, so what is attached is what was looked at.
func (held mountsHeld) attached(target types.ContainerJSON) *container.HostConfig {
	if !slices.ContainsFunc(target.Mounts, withheldFromHelpers) {
		return confineHelper(&container.HostConfig{VolumesFrom: []string{target.ID + held.volumesFromSuffix()}})
	}
	binds, mounts := held.mountsGiven(target.Mounts, volumeSubpaths(target.HostConfig))
	return confineHelper(&container.HostConfig{Binds: binds, Mounts: mounts})
}

// attachedHostConfig returns the HostConfig for a helper that holds the
// target's mounts read-only, or each as the target holds it. It is never asked
// for a helper that writes everywhere: --volumes-from cannot lift a read-only
// mount, so that one goes through restoreHostConfig.
func attachedHostConfig(ctx context.Context, c *client.Client, targetID string, held mountsHeld) (*container.HostConfig, error) {
	target, err := c.ContainerInspect(ctx, targetID)
	if err != nil {
		return nil, fmt.Errorf("reading the target's mounts for a helper: %w", err)
	}
	if target.ContainerJSONBase == nil {
		return nil, errTargetNotDescribed
	}
	return held.attached(target), nil
}

// readerHostConfig returns the HostConfig for a helper that only READS the
// target's mounts.
func readerHostConfig(ctx context.Context, c *client.Client, targetID string) (*container.HostConfig, error) {
	return attachedHostConfig(ctx, c, targetID, heldReadOnly)
}
