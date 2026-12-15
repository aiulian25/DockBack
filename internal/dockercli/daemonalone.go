package dockercli

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
)

// Asking the daemon alone about a path no helper is given.
//
// A restore asks which of a container's bind sources the host has, whatever
// they are: a source the host has not is one the daemon refuses, or invents. A
// container that drives Docker mounts the daemon's socket, and one that watches
// the host mounts its root. A helper given either of those, even to look at it,
// is given the daemon or the host.
//
// So no helper is given the socket, or a folder it lies in. The daemon is asked
// about those for a container it cannot make: one from an image no daemon has.
// It checks every bind source before it looks for the image, so it still names
// a source the host has not, and when the host has them all it says only that
// the image is not there. Nothing is created either way. Whether such a path is
// a folder or a file is not learnt, because that would take a look.

const (
	// DaemonSocketPath is where a Docker daemon listens on its host, and
	// daemonSocketLinkedPath where that name leads on a host whose /var/run is
	// a link to /run.
	DaemonSocketPath       = "/var/run/docker.sock"
	daemonSocketLinkedPath = "/run/docker.sock"
	// imageNoDaemonHas is an image id that no image has. A create that names it
	// is refused, after its bind sources were checked.
	imageNoDaemonHas = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	// imageMissingMarker is in the daemon's refusal of a create whose image it
	// does not have.
	imageMissingMarker = "No such image"
	// absentPathPrefix starts a name the host cannot have: the rest of it is
	// random.
	absentPathPrefix = "/dockback-not-there-"
)

// daemonSocketPaths are the names the daemon's socket goes by on its host.
var daemonSocketPaths = []string{DaemonSocketPath, daemonSocketLinkedPath}

var (
	// errDaemonLooksForTheImageFirst is a daemon whose refusal for the image
	// comes before it has checked the bind sources: its refusals say nothing
	// about what the host has.
	errDaemonLooksForTheImageFirst = errors.New("this daemon does not refuse a missing bind source before it looks for the image, so it cannot be asked what its host has")
	// errUnmakeableHelperMade is a daemon that made a container from
	// imageNoDaemonHas.
	errUnmakeableHelperMade = errors.New("the daemon made a container from an image id that no image has")
)

// ReachesDaemonSocket reports whether a host path is the daemon's socket, or a
// folder it lies in. The host's root is one. No helper is given a container's
// mount of such a path, and so no backup holds one.
func ReachesDaemonSocket(hostPath string) bool {
	folder := strings.TrimSuffix(path.Clean(hostPath), "/") + "/"
	return slices.ContainsFunc(daemonSocketPaths, func(socket string) bool {
		return strings.HasPrefix(socket+"/", folder)
	})
}

// splitWithheld separates the paths a helper may be given from the ones no
// helper is given.
func splitWithheld(looks []hostLook) (given, withheld []hostLook) {
	for _, look := range looks {
		if ReachesDaemonSocket(look.source) {
			withheld = append(withheld, look)
			continue
		}
		given = append(given, look)
	}
	return given, withheld
}

// refusedForTheImage reports whether the daemon refused a create only because
// it does not have the image.
func refusedForTheImage(refusal error) bool {
	return client.IsErrNotFound(refusal) && strings.Contains(refusal.Error(), imageMissingMarker)
}

// refusedCreator asks the daemon for a helper it cannot make, so it creates
// none. A refusal for the image means the daemon found every bind source, and
// is no error here.
func refusedCreator(c *client.Client) helperCreator {
	return func(ctx context.Context, mounts []mount.Mount) (string, error) {
		created, err := c.ContainerCreate(ctx, lookerConfig(imageNoDaemonHas), confineLooker(&container.HostConfig{Mounts: mounts}), nil, nil, "")
		if err == nil {
			removeContainer(c, created.ID)
			return "", errUnmakeableHelperMade
		}
		if refusedForTheImage(err) {
			return "", nil
		}
		return "", err
	}
}

// namesAnAbsentSource asks about a path the host cannot have. The daemon has to
// name it as missing: one that looks for the image first would call every path
// present.
func namesAnAbsentSource(ctx context.Context, refuse helperCreator) error {
	absent := absentPathPrefix + rand.Text()
	_, there, _, err := createGivenOnly(ctx, refuse, []hostLook{{asked: absent, source: absent, target: hostLookFirst}})
	if err != nil {
		return fmt.Errorf("asking the daemon about a path that is not there: %w", err)
	}
	if len(there) > 0 {
		return errDaemonLooksForTheImageFirst
	}
	return nil
}

// askDaemonAlone adds to kinds what the daemon says of the paths no helper is
// given: missing, or there.
func askDaemonAlone(ctx context.Context, refuse helperCreator, withheld []hostLook, kinds map[string]HostPathKind) error {
	if len(withheld) == 0 {
		return nil
	}
	if err := namesAnAbsentSource(ctx, refuse); err != nil {
		return err
	}
	_, there, missing, err := createGivenOnly(ctx, refuse, withheld)
	if err != nil {
		return fmt.Errorf("asking the daemon about a path no helper is given: %w", err)
	}
	for _, look := range missing {
		kinds[look.asked] = HostPathMissing
	}
	for _, look := range there {
		kinds[look.asked] = HostPathPresent
	}
	return nil
}
