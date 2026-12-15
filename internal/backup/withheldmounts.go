package backup

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/client"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// What a backup and a restore leave out because no helper is given it.
//
// A helper is given a container's own mounts, and never one whose source is the
// Docker socket or a folder the socket lies in (dockercli/helpermounts.go). A
// backup made before that held such a folder like any other bind: the host's
// /var/run under a monitoring container, say. A restore cannot write it back,
// because the helper that writes is not given it, and it was the host's own to
// begin with. So what a backup holds at such a mount is left out of the
// restore, the restore says so, and its checks do not look for it there. A
// backup whose saved selection still names such a mount says that it no longer
// holds it.

// notRestored is what a restore leaves out of one backup.
type notRestored struct {
	// leftOut is, by destination, the host path of each recorded mount no helper
	// is given.
	leftOut map[string]string
	// recorded is every destination the backup recorded. A path of the container
	// belongs to the deepest of them that holds it, so a mount that lies inside
	// a left-out one, and is given to the helper, is still restored and checked.
	recorded []string
}

// recordedDestinations lists where the mounts a backup recorded lie in the
// container.
func recordedDestinations(man *Manifest) []string {
	var destinations []string
	for _, refs := range [][]VolumeRef{man.Volumes, man.MountedBinds} {
		for _, ref := range refs {
			destinations = append(destinations, normalizeMountDest(ref.Destination))
		}
	}
	return destinations
}

// leftOutOfRestore works out what a restore of this backup into a container
// with these mounts leaves out: each mount the backup recorded at a place that
// now lies in a mount no helper is given. That is a mount recorded where the
// container mounts such a folder, and a mount recorded inside that folder which
// the container no longer has: its files would land in the folder itself.
func leftOutOfRestore(man *Manifest, targetMounts []types.MountPoint) notRestored {
	left := notRestored{leftOut: map[string]string{}}
	if man == nil {
		return left
	}
	left.recorded = recordedDestinations(man)
	for _, destination := range left.recorded {
		source, withheld := withheldMountHolding(targetMounts, destination)
		if !withheld {
			continue
		}
		left.leftOut[destination] = source
	}
	return left
}

// holds reports whether a path of the container lies in a mount that is left
// out.
func (left notRestored) holds(containerPath string) bool {
	_, leftOut := left.leftOut[deepestMountHolding(left.recorded, containerPath)]
	return leftOut
}

// deepestMountHolding returns the mount a path of the container lies in: with
// one mount inside another, the inner one. Empty when it lies in none.
func deepestMountHolding(destinations []string, containerPath string) string {
	deepest := ""
	for _, destination := range destinations {
		if !holdsPath(destination, containerPath) || len(destination) <= len(deepest) {
			continue
		}
		deepest = destination
	}
	return deepest
}

// refsKept returns the recorded mounts that are restored. One that lay inside
// a left-out mount no longer has a parent whose walk covers it, and stands on
// its own.
func (left notRestored) refsKept(refs []VolumeRef) []VolumeRef {
	var kept []VolumeRef
	for _, ref := range refs {
		if _, leftOut := left.leftOut[normalizeMountDest(ref.Destination)]; leftOut {
			continue
		}
		if _, parentLeftOut := left.leftOut[normalizeMountDest(ref.NestedIn)]; parentLeftOut {
			ref.NestedIn = ""
		}
		kept = append(kept, ref)
	}
	return kept
}

// sqliteDumpsKept returns the recorded SQLite snapshots whose database lies in
// a mount that is restored.
func (left notRestored) sqliteDumpsKept(dumps []SQLiteRef) []SQLiteRef {
	var kept []SQLiteRef
	for _, dump := range dumps {
		if left.holds(dump.Source) {
			continue
		}
		kept = append(kept, dump)
	}
	return kept
}

// certificatesKept returns the recorded certificates that lie in a mount that
// is restored. A restore reads back each certificate it is told of, and ends
// with an error for one that is not there.
func (left notRestored) certificatesKept(certificates []CertRef) []CertRef {
	var kept []CertRef
	for _, certificate := range certificates {
		if left.holds(certificate.Path) {
			continue
		}
		kept = append(kept, certificate)
	}
	return kept
}

// removalsKept returns the paths a delta says were removed or replaced since
// its parent, without the ones that lie in a left-out mount. A delta names a
// path as the index does. The helper that removes them is not given a left-out
// mount, so it is not asked about a path in one.
func (left notRestored) removalsKept(removals []string) []string {
	var kept []string
	for _, removal := range removals {
		if left.holds("/" + removal) {
			continue
		}
		kept = append(kept, removal)
	}
	return kept
}

// manifestKept returns the manifest as the restore reads it: without what is
// left out. The manifest it was given is not changed.
func (left notRestored) manifestKept(man *Manifest) *Manifest {
	if man == nil || len(left.leftOut) == 0 {
		return man
	}
	kept := *man
	kept.Volumes = left.refsKept(man.Volumes)
	kept.MountedBinds = left.refsKept(man.MountedBinds)
	kept.SQLiteDumps = left.sqliteDumpsKept(man.SQLiteDumps)
	kept.Certificates = left.certificatesKept(man.Certificates)
	kept.Deleted = left.removalsKept(man.Deleted)
	kept.Replaced = left.removalsKept(man.Replaced)
	return &kept
}

// generationManifest reads the manifest of one generation of a chain as the
// restore reads it: without what is left out.
func (left notRestored) generationManifest(generation *store.Backup) *Manifest {
	man := &Manifest{}
	_ = unmarshal(generation.ManifestJSON, man)
	return left.manifestKept(man)
}

// indexKept returns the file index without the files of a left-out mount. An
// index names a file by its path in the container, without the leading slash.
func (left notRestored) indexKept(idx VolIndex) VolIndex {
	if len(left.leftOut) == 0 {
		return idx
	}
	kept := idx
	kept.Entries = nil
	for _, entry := range idx.Entries {
		if left.holds("/" + entry.Path) {
			continue
		}
		kept.Entries = append(kept.Entries, entry)
	}
	return kept
}

// ErrWithheldMount is a file that lies where its container mounts the Docker
// socket, or a folder the socket lies in. A restore of one file is the daemon's
// own copy into the container, which would write there, and the helper that
// first sets the present file aside is not given that mount. So the file is
// not put back.
var ErrWithheldMount = errors.New("this file lies where the container mounts the Docker socket, or a folder the socket lies in, and DockBack writes nothing there")

// withheldMountHolding returns the host path of the mount a path of the
// container lies in, when that mount is one no helper is given. With one mount
// inside another the inner one decides.
func withheldMountHolding(targetMounts []types.MountPoint, containerPath string) (string, bool) {
	destinations := make([]string, 0, len(targetMounts))
	for _, point := range targetMounts {
		destinations = append(destinations, normalizeMountDest(point.Destination))
	}
	deepest := deepestMountHolding(destinations, containerPath)
	if deepest == "" {
		return "", false
	}
	for _, point := range dockercli.WithheldMounts(targetMounts) {
		if normalizeMountDest(point.Destination) == deepest {
			return point.Source, true
		}
	}
	return "", false
}

// refusalOfAWithheldMount is ErrWithheldMount for a path of the target that
// lies in such a mount, and nil for any other path.
func refusalOfAWithheldMount(ctx context.Context, cli *client.Client, targetID, containerPath string) error {
	target, err := cli.ContainerInspect(ctx, targetID)
	if err != nil {
		return fmt.Errorf("reading what the target mounts: %w", err)
	}
	source, withheld := withheldMountHolding(target.Mounts, containerPath)
	if !withheld {
		return nil
	}
	return fmt.Errorf("%w: %s is mounted from %s on this host", ErrWithheldMount, containerPath, source)
}

// selectionNames returns the destinations a backup's mount selection names: the
// ones the backup was asked for, or else the ones saved for the container.
func (e *Engine) selectionNames(opts Options, containerName string) []string {
	if opts.IncludeMounts != nil {
		return opts.IncludeMounts
	}
	saved, _, _ := e.loadMountSelection(opts.NodeID, containerName)
	return saved
}

// sayWhatTheSelectionNoLongerHolds tells a backup's log of each mount its
// selection names and no backup holds. A selection saved before helpers were
// kept from the Docker socket may name a folder the socket lies in, and the
// backups made from it held that folder.
func (e *Engine) sayWhatTheSelectionNoLongerHolds(id string, opts Options, containerName string, mounts []types.MountPoint) {
	withheld := dockercli.WithheldMounts(mounts)
	if len(withheld) == 0 {
		return
	}
	named := setOf(e.selectionNames(opts, containerName))
	for _, point := range withheld {
		destination := normalizeMountDest(point.Destination)
		if !named[destination] {
			continue
		}
		e.logf(id, "INFO", "The mount selection names %s, which this container mounts from %s: the Docker socket, or a folder it lies in. No helper is given that mount, so it is not part of this backup",
			destination, point.Source)
	}
}

// leavingOut works out what a restore of this backup into a container with
// these mounts leaves out, tells the restore's log, and returns it with the
// manifest as the restore reads it.
func (e *Engine) leavingOut(b *store.Backup, man *Manifest, targetMounts []types.MountPoint) (notRestored, *Manifest) {
	left := leftOutOfRestore(man, targetMounts)
	e.sayWhatIsLeftOut(b, left)
	return left, left.manifestKept(man)
}

// sayWhatIsLeftOut tells the restore's log of each mount the backup holds and
// the restore leaves alone, in the order of their destinations.
func (e *Engine) sayWhatIsLeftOut(b *store.Backup, left notRestored) {
	destinations := make([]string, 0, len(left.leftOut))
	for destination := range left.leftOut {
		destinations = append(destinations, destination)
	}
	sort.Strings(destinations)
	for _, destination := range destinations {
		e.logf(b.ID, "WARN", "This backup holds %s, which this container mounts from %s on this host: the Docker socket, or a folder it lies in. No helper is given that mount, so that part of the backup is not restored and what the host has there is left as it is",
			destination, left.leftOut[destination])
	}
}
