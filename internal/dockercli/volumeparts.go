package dockercli

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
)

// The part of a volume a container mounts, where the volume does not hold it.
//
// A container may mount a part of a volume and not the whole. The daemon makes
// such a container, and a helper that is given the same part, and then starts
// neither unless the volume holds the part: "cannot access path". A volume that
// was lost and is made anew is empty, so a restore makes the part before it
// makes or starts anything that mounts it. Bind sources are made for the same
// reason (bindpaths.go).
//
// The helper that makes a part is given that one volume, whole, at a place of
// its own, and nothing else. It makes what is missing and leaves what is there:
// the daemon mounts a part that is one file, and a part that lies behind a link
// inside the volume, and a restore refuses neither. A volume that is not there
// at all is made by the daemon for the helper, as it would be for the container
// a moment later.

const (
	// volumePartMount is where the helper is given the volume it makes a part
	// of. Nothing is copied into the volume from there: the helper's image has
	// nothing at that place.
	volumePartMount   = "/dockback-volume"
	volumePartTimeout = 3 * time.Minute
	// volumePartHelperLife is how long the helper waits to be told what to
	// make, in seconds, before it ends by itself.
	volumePartHelperLife = "180"
	// partWasMade is what the helper prints when it made a folder.
	partWasMade = "made"
	// modeOfAMadeFolder is the mode each folder is made with. It is said to
	// mkdir rather than left to the umask: the script runs by exec, and the
	// daemon gives a process run that way a umask of 0000, which would leave
	// every folder it makes writable by anyone.
	modeOfAMadeFolder = "755"
	// nameOfTheScript is what the helper's shell is told its script is called.
	nameOfTheScript = "make-part"
	// makePartScript makes, under the folder it is given first, one folder
	// inside the other for each further argument that is not there, and prints
	// partWasMade when it made any. Each name is looked at before it is
	// entered, and what is there is left as it is, a file included: a part may
	// be one file. A link ends the work. What a link leads to is the daemon's
	// to find, which follows it inside the volume, and a folder made through
	// one would lie wherever whoever wrote the link chose. A file on the way to
	// the part is not replaced either: the folder inside it cannot be made, and
	// the script ends with what mkdir says of that.
	makePartScript = `at="$1"; shift; made=""
for folder; do
  at="$at/$folder"
  if [ -L "$at" ]; then break; fi
  if [ -e "$at" ]; then continue; fi
  mkdir -m ` + modeOfAMadeFolder + ` -- "$at" || exit 1
  made="` + partWasMade + `"
done
echo "$made"`
)

// VolumePart is a part of a named volume that a container mounts.
type VolumePart struct {
	Volume      string // the volume's name
	Subpath     string // the part, from the volume's root
	Destination string // where the container mounts it
	NoCopy      bool   // the container asked that nothing of its image be copied into the part
}

// ContainerVolumeParts lists the parts of named volumes that a container mounts,
// read from its saved inspect JSON, in the order it mounts them. A container
// that mounts its volumes whole has none.
func ContainerVolumeParts(inspectJSON []byte) []VolumePart {
	var described types.ContainerJSON
	if err := json.Unmarshal(inspectJSON, &described); err != nil {
		return nil
	}
	if described.ContainerJSONBase == nil {
		return nil
	}
	return VolumePartsMountedBy(described.HostConfig)
}

// VolumePartsMountedBy lists the parts of named volumes that a container
// created with these settings mounts, in the order it mounts them. The daemon's
// list of a container's mount points does not say which part of a volume a
// mount is, and the settings do.
func VolumePartsMountedBy(hostConfig *container.HostConfig) []VolumePart {
	if hostConfig == nil {
		return nil
	}
	var parts []VolumePart
	for _, asked := range hostConfig.Mounts {
		if !mountsPartOfAVolume(asked) || asked.Source == "" {
			continue
		}
		parts = append(parts, VolumePart{
			Volume: asked.Source, Subpath: asked.VolumeOptions.Subpath, Destination: asked.Target,
			NoCopy: asked.VolumeOptions.NoCopy,
		})
	}
	return parts
}

// foldersOfAPart returns the folders a part of a volume lies in, the outermost
// first and the part itself last. A part that is absolute, that leaves the
// volume, or that names nothing in it, is refused: the daemon mounts no such
// part either.
func foldersOfAPart(subpath string) ([]string, error) {
	cleaned := path.Clean(subpath)
	leavesTheVolume := cleaned == ".." || strings.HasPrefix(cleaned, "../")
	if cleaned == "." || path.IsAbs(cleaned) || leavesTheVolume {
		return nil, fmt.Errorf("%q is not a path inside a volume", subpath)
	}
	return strings.Split(cleaned, "/"), nil
}

// EnsureVolumeParts makes each part that its volume does not hold, and returns
// the ones it made. It stops at the first part it cannot make, with an error
// that names it: the container would not start without it.
func EnsureVolumeParts(ctx context.Context, c *client.Client, parts []VolumePart) ([]VolumePart, error) {
	if len(parts) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, volumePartTimeout)
	defer cancel()

	if err := ensureSidecar(ctx, c); err != nil {
		return nil, err
	}
	var made []VolumePart
	for _, part := range parts {
		wasMade, err := ensureVolumePart(ctx, c, part)
		if err != nil {
			return made, fmt.Errorf("the part %q of the volume %q: %w", part.Subpath, part.Volume, err)
		}
		if wasMade {
			made = append(made, part)
		}
	}
	return made, nil
}

// ensureVolumePart runs one helper that is given the part's volume alone, and
// reports whether the part had to be made.
func ensureVolumePart(ctx context.Context, c *client.Client, part VolumePart) (bool, error) {
	folders, err := foldersOfAPart(part.Subpath)
	if err != nil {
		return false, err
	}
	wholeVolume := mount.Mount{
		Type: mount.TypeVolume, Source: part.Volume, Target: volumePartMount,
		VolumeOptions: &mount.VolumeOptions{NoCopy: true},
	}
	created, err := c.ContainerCreate(ctx,
		&container.Config{Image: sidecarRef(), Cmd: []string{"sleep", volumePartHelperLife}, Labels: sidecarLabels()},
		confineHelper(&container.HostConfig{Mounts: []mount.Mount{wholeVolume}}), nil, nil, "")
	if err != nil {
		return false, fmt.Errorf("volume-part sidecar create: %w", err)
	}
	defer removeContainer(c, created.ID)
	if err := c.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		return false, fmt.Errorf("volume-part sidecar start: %w", err)
	}
	makeIt := append([]string{"sh", "-c", makePartScript, nameOfTheScript, volumePartMount}, folders...)
	said, err := ExecCapture(ctx, c, created.ID, makeIt)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(said)) == partWasMade, nil
}
