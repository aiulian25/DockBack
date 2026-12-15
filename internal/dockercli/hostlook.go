package dockercli

import (
	"context"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
)

// Giving a helper one host path instead of the host (SP-4).
//
// The helpers that check which bind sources a host has, measure the room on a
// filesystem and read a compose file used to mount the host's root, read-only,
// and walk to their path inside it. Each was handed every folder of the host to
// answer a question about one.
//
// They are now given the path itself. That takes knowing whether it is there:
// the legacy bind syntax invents a missing source as an empty directory, and a
// check must not create what it checks for. The mount API refuses a missing
// source instead, naming it, before anything is created. So the daemon is asked
// for the helper, and its refusal is the answer.

const (
	// hostLookMountPrefix is where a helper finds what it was given: the path
	// asked about n-th at hostLookMountPrefix followed by n. No host path
	// reaches a shell.
	hostLookMountPrefix = "/dockback-look/"
	// hostLookFirst is where a helper that is given one thing finds it.
	hostLookFirst = hostLookMountPrefix + "0"
	// hostLookUser is who a helper that only looks runs as. Telling a folder
	// from a file and reading a filesystem's size take no privilege, so it is
	// nobody and holds no capability: it can read in what it is given only what
	// every user of that host may read.
	hostLookUser     = "65534:65534"
	hostLookLifetime = "60"
	// bindSourceMissingMarker precedes the path in the daemon's refusal of a
	// bind whose source the host does not have.
	bindSourceMissingMarker = "bind source path does not exist: "
	// maxHostLooks bounds one helper's mount list, like maxHostEnsureBinds.
	maxHostLooks = 32
)

// hostLook is one host path a helper is to be given, read-only.
type hostLook struct {
	asked  string // the path as the caller named it
	source string // the same path, clean, as the daemon is asked for it
	target string // where the helper finds it
}

// helperCreator creates one helper that is given these mounts, and returns its
// id. The one that asks the daemon alone (daemonalone.go) creates none, and
// its id is always "".
type helperCreator func(ctx context.Context, mounts []mount.Mount) (string, error)

// hostLooksFor gives each path its own mount point. A path that is not absolute
// cannot be a bind source, so it gets none and the caller gets no verdict on it.
func hostLooksFor(paths []string) []hostLook {
	looks := make([]hostLook, 0, len(paths))
	for index, asked := range paths {
		if !path.IsAbs(asked) || strings.ContainsRune(asked, 0) {
			continue
		}
		looks = append(looks, hostLook{asked: asked, source: path.Clean(asked), target: hostLookMountPrefix + strconv.Itoa(index)})
	}
	return looks
}

// readOnlyBinds mounts each path read-only and by itself: a filesystem mounted
// somewhere beneath it does not come along.
func readOnlyBinds(looks []hostLook) []mount.Mount {
	mounts := make([]mount.Mount, 0, len(looks))
	for _, look := range looks {
		mounts = append(mounts, mount.Mount{
			Type: mount.TypeBind, Source: look.source, Target: look.target, ReadOnly: true,
			BindOptions: &mount.BindOptions{NonRecursive: true},
		})
	}
	return mounts
}

// missingBindSource reads a refused create. It reports which of the paths the
// daemon named as not there, and false for any other refusal: only the daemon's
// own word about one of these paths makes it missing.
func missingBindSource(refusal error, looks []hostLook) (index int, named bool) {
	_, source, refusedForOne := strings.Cut(refusal.Error(), bindSourceMissingMarker)
	if !refusedForOne {
		return 0, false
	}
	index = slices.IndexFunc(looks, func(look hostLook) bool { return look.source == source })
	return index, index >= 0
}

// createGivenOnly creates a helper that is given exactly the paths the host
// has, and reports the ones it has not. The daemon names one missing path per
// refusal, so the helper is asked for again without it until none is refused.
// No helper is created when the host has none of the paths: id is then "".
func createGivenOnly(ctx context.Context, create helperCreator, looks []hostLook) (id string, there, missing []hostLook, err error) {
	there = slices.Clone(looks)
	for len(there) > 0 {
		id, err = create(ctx, readOnlyBinds(there))
		if err == nil {
			return id, there, missing, nil
		}
		gone, named := missingBindSource(err, there)
		if !named {
			return "", nil, nil, err
		}
		missing = append(missing, there[gone])
		there = slices.Delete(there, gone, gone+1)
	}
	return "", nil, missing, nil
}

// createGivenNearest creates a helper that is given hostPath, or the nearest
// folder above it when the host has no such path yet, and reports which.
func createGivenNearest(ctx context.Context, create helperCreator, hostPath string) (id, given string, err error) {
	given = path.Clean(hostPath)
	for {
		id, _, _, err = createGivenOnly(ctx, create, []hostLook{{asked: given, source: given, target: hostLookFirst}})
		if err != nil || id != "" || given == "/" {
			return id, given, err
		}
		given = path.Dir(given)
	}
}

// lookerConfig is what a helper that only looks is made from: this image, as
// nobody, with nothing to do but wait for the look.
func lookerConfig(image string) *container.Config {
	return &container.Config{Image: image, Cmd: []string{"sleep", hostLookLifetime}, User: hostLookUser, Labels: sidecarLabels()}
}

// lookerCreator creates helpers that only look at what they are given.
func lookerCreator(c *client.Client) helperCreator {
	return func(ctx context.Context, mounts []mount.Mount) (string, error) {
		created, err := c.ContainerCreate(ctx, lookerConfig(sidecarRef()), confineLooker(&container.HostConfig{Mounts: mounts}), nil, nil, "")
		return created.ID, err
	}
}

// hostLookScript prints "<mount point> <kind>" for each path the helper was given.
func hostLookScript(looks []hostLook) string {
	var script strings.Builder
	script.WriteString("for given in")
	for _, look := range looks {
		script.WriteString(" " + shQuote(look.target))
	}
	script.WriteString(`; do if [ -d "$given" ]; then echo "$given ` + string(HostPathDir) + `"; `)
	script.WriteString(`elif [ -e "$given" ]; then echo "$given ` + string(HostPathFile) + `"; fi; done`)
	return script.String()
}

// parseHostLook reads the script's output back, by the path each mount point
// stands for. A line it cannot understand is dropped rather than guessed at: no
// verdict is safer than a wrong one.
func parseHostLook(out string, looks []hostLook) map[string]HostPathKind {
	askedAt := make(map[string]string, len(looks))
	for _, look := range looks {
		askedAt[look.target] = look.asked
	}
	kinds := map[string]HostPathKind{}
	for _, line := range strings.Split(out, "\n") {
		target, kind, found := strings.Cut(strings.TrimRight(line, "\r"), " ")
		asked, given := askedAt[target]
		understood := HostPathKind(kind) == HostPathDir || HostPathKind(kind) == HostPathFile
		if !found || !given || !understood {
			continue
		}
		kinds[asked] = HostPathKind(kind)
	}
	return kinds
}
