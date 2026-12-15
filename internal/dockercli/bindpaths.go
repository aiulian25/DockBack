// Bind-source preflight for cross-host restores (F81 companion).
//
// A restore replays the source container's bind mounts verbatim, after the
// optional host-path remap. On the machine the container came FROM every source
// existed; on a new machine they usually do not, and the daemon's two behaviours
// are both wrong for us:
//
//   - a spec that uses the Mounts API is refused outright, naming only the FIRST
//     missing path — so an operator discovers the rest one failed restore at a
//     time;
//   - a spec that uses legacy Binds silently invents an empty DIRECTORY, even
//     where the container expects a FILE. That is how a mounted secret becomes a
//     directory and the application starts up broken rather than not at all.
//
// So DockBack looks before it leaps: learn which sources the target has first,
// creating nothing, and let the caller report all of them together.
package dockercli

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
)

const hostProbeTimeout = 90 * time.Second

// HostPathKind is what the target host has at a probed path.
type HostPathKind string

const (
	HostPathMissing HostPathKind = "missing"
	HostPathDir     HostPathKind = "directory"
	HostPathFile    HostPathKind = "file"
	// HostPathPresent is a path the host has and no helper looked at
	// (daemonalone.go): whether it is a folder or a file is not known.
	HostPathPresent HostPathKind = "present"
)

// BindMount is one host-path bind a recreated container would need, as recorded
// in its saved `docker inspect`.
type BindMount struct {
	Source      string // absolute path on the host
	Destination string // path inside the container
}

// ContainerBindMounts returns the host-path binds a recreated container would
// make, read from its saved inspect JSON: HostConfig.Binds source segments and
// Mounts[] entries of Type=="bind".
//
// Named-volume sources (no leading '/') are not host paths and are never
// returned — Docker creates those on demand, which is correct for a volume and
// exactly what F90 already handles.
//
// Deduplicated by source and sorted, so a report built from it is stable.
func ContainerBindMounts(inspectJSON []byte) []BindMount {
	var insp types.ContainerJSON
	if err := json.Unmarshal(inspectJSON, &insp); err != nil {
		return nil
	}
	bySource := map[string]string{}
	if insp.HostConfig != nil {
		for _, bind := range insp.HostConfig.Binds {
			source, rest, found := strings.Cut(bind, ":")
			if !found || !strings.HasPrefix(source, "/") {
				continue
			}
			destination, _, _ := strings.Cut(rest, ":") // drop any ":ro"/":z" options
			if _, seen := bySource[source]; !seen {
				bySource[source] = destination
			}
		}
	}
	// HostConfig.Mounts is where compose long-syntax and `--mount` put a bind,
	// and it is the field ContainerCreate reads — so a bind declared only there
	// must be found here, or the restore prepares a path the daemon never asks
	// for and is refused over the one it does.
	if insp.HostConfig != nil {
		for _, m := range insp.HostConfig.Mounts {
			if m.Type != mount.TypeBind || !strings.HasPrefix(m.Source, "/") {
				continue
			}
			if _, seen := bySource[m.Source]; !seen {
				bySource[m.Source] = m.Target
			}
		}
	}
	for _, m := range insp.Mounts {
		if m.Type != "bind" || !strings.HasPrefix(m.Source, "/") {
			continue
		}
		if _, seen := bySource[m.Source]; !seen {
			bySource[m.Source] = m.Destination
		}
	}
	out := make([]BindMount, 0, len(bySource))
	for source, destination := range bySource {
		out = append(out, BindMount{Source: source, Destination: destination})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Source < out[j].Source })
	return out
}

// ProbeHostPaths reports what the node's host filesystem has at each absolute
// path. Paths that cannot be probed at all are reported as missing by the
// caller's own reading of the returned map — an absent key means the probe
// produced no verdict for it, which is deliberately distinct from "missing".
//
// The helper is given the paths asked about and nothing else of the host, each
// read-only and by itself, and runs as nobody with nothing but `[ -d ]` and
// `[ -e ]`. Which of them the host has is the daemon's word (hostlook.go): it
// refuses a missing bind source through the mount API and creates nothing,
// which is the point — the daemon's willingness to invent them is the hazard
// this exists to get ahead of.
//
// The daemon's own socket, and a folder it lies in, are given to no helper. The
// daemon alone is asked whether the host has those (daemonalone.go), and one
// that is there comes back as HostPathPresent.
func ProbeHostPaths(ctx context.Context, c *client.Client, paths []string) (map[string]HostPathKind, error) {
	kinds := map[string]HostPathKind{}
	looks, withheld := splitWithheld(hostLooksFor(paths))
	ctx, cancel := context.WithTimeout(ctx, hostProbeTimeout)
	defer cancel()

	if err := askDaemonAlone(ctx, refusedCreator(c), withheld, kinds); err != nil {
		return nil, err
	}
	if len(looks) == 0 {
		return kinds, nil
	}
	if err := ensureSidecar(ctx, c); err != nil {
		return nil, err
	}
	for start := 0; start < len(looks); start += maxHostLooks {
		batch := looks[start:min(start+maxHostLooks, len(looks))]
		if err := probeHostLooks(ctx, c, batch, kinds); err != nil {
			return nil, err
		}
	}
	return kinds, nil
}

// probeHostLooks adds one batch's verdicts to kinds.
func probeHostLooks(ctx context.Context, c *client.Client, looks []hostLook, kinds map[string]HostPathKind) error {
	id, there, missing, err := createGivenOnly(ctx, lookerCreator(c), looks)
	if err != nil {
		return fmt.Errorf("host-path probe sidecar create: %w", err)
	}
	for _, look := range missing {
		kinds[look.asked] = HostPathMissing
	}
	if id == "" {
		return nil
	}
	defer removeContainer(c, id)
	if err := c.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
		return fmt.Errorf("host-path probe sidecar start: %w", err)
	}
	out, err := ExecCapture(ctx, c, id, []string{"sh", "-c", hostLookScript(there)})
	if err != nil {
		return fmt.Errorf("host-path probe: %w", err)
	}
	for asked, kind := range parseHostLook(string(out), there) {
		kinds[asked] = kind
	}
	return nil
}

// Creating the bind sources a target does not have.
//
// The mount points are numbered under one prefix, and each is the narrowest
// thing that can do the work rather than a bind of / to walk in. A directory to
// create is bound itself: the daemon makes it, and the helper only gives it its
// owner and mode, so it can reach nothing beside it (SP-4). A file to create is
// reached through the folder it belongs in, because a file can only be made by
// way of its folder; that folder is bound once however many files it gets. The
// socket-proxy would permit a wider bind — that is not the point; the point is
// what a bug in here could do with it.
const (
	hostEnsureMountPrefix = "/dockback-ensure"
	hostEnsureTimeout     = 3 * time.Minute
	// Bounds one sidecar's mount list, so a container with a pathological number
	// of binds is handled in batches rather than in one create nobody sized for.
	maxHostEnsureBinds = 32
)

// HostPathSpec is one bind source EnsureHostPaths must bring into existence, and
// what it should be when it does.
//
// Kind is required and never inferred. Creating a directory where the container
// expects a file is the exact failure this whole path exists to prevent, so a
// spec that does not say which it is gets skipped rather than guessed at.
type HostPathSpec struct {
	Path  string // absolute host path
	Kind  string // MountKindDir | MountKindFile
	Owner string // "uid:gid"; applied only when it parses as one
	Mode  string // octal bits; applied only when they parse
}

// hostEnsureBind is one writable bind a helper is given to create bind sources.
type hostEnsureBind struct {
	source string // the host path bound
	// directory is set when source is itself the directory to bring into existence.
	directory *HostPathSpec
	// files are the placeholders to create in source.
	files []HostPathSpec
}

// EnsureHostPaths creates each missing bind source on the node's host
// filesystem, as the kind it is meant to be and with the ownership and mode the
// backup recorded.
//
// Best-effort by design, and the caller must treat it that way: it reports only
// whether the sidecar itself could run, never whether an individual path landed.
// One path failing must not stop the others — a restore that creates six of
// seven directories and names the seventh is far more useful than one that
// stops at the first. The caller re-probes afterwards, and that probe, not this
// function's return, is what decides whether the restore may continue.
func EnsureHostPaths(ctx context.Context, c *client.Client, specs []HostPathSpec) error {
	binds := hostEnsureBinds(specs)
	if len(binds) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, hostEnsureTimeout)
	defer cancel()

	if err := ensureSidecar(ctx, c); err != nil {
		return err
	}
	for start := 0; start < len(binds); start += maxHostEnsureBinds {
		batch := binds[start:min(start+maxHostEnsureBinds, len(binds))]
		if err := ensureHostPathBatch(ctx, c, batch); err != nil {
			return err
		}
	}
	return nil
}

// hostEnsureBinds validates every spec and works out what to bind for it: each
// directory by itself, and each folder that gets file placeholders once.
//
// Validation happens here as well as in the caller's planning, deliberately: the
// planner decides what to TELL the operator, this decides what actually reaches
// a command. A path that fails is dropped silently because the caller's re-probe
// will report it as still missing, which is the honest outcome either way.
func hostEnsureBinds(specs []HostPathSpec) []hostEnsureBind {
	var binds []hostEnsureBind
	folderAt := map[string]int{}
	for _, spec := range specs {
		parent, base, err := validateHostPath(spec.Path, "bind mount source")
		if err != nil {
			continue
		}
		if spec.Kind == MountKindDir {
			binds = append(binds, hostEnsureBind{source: path.Join(parent, base), directory: &spec})
			continue
		}
		if spec.Kind != MountKindFile {
			continue
		}
		index, bound := folderAt[parent]
		if !bound {
			index = len(binds)
			folderAt[parent] = index
			binds = append(binds, hostEnsureBind{source: parent})
		}
		binds[index].files = append(binds[index].files, spec)
	}
	return binds
}

// hostEnsureScript builds the fixed script one batch runs. Pure, so the quoting
// and the file-vs-directory distinction are testable without a daemon.
//
// A directory needs no command to exist: it is the bind's own source, which the
// daemon makes when the helper starts. No `set -e`: each path is independent,
// and one that cannot be created must not take the rest of them down with it.
func hostEnsureScript(binds []hostEnsureBind) string {
	var script strings.Builder
	for i, bind := range binds {
		mount := hostEnsureMountPrefix + strconv.Itoa(i)
		if bind.directory != nil {
			script.WriteString(ownerAndModeCommands(*bind.directory, mount))
		}
		for _, file := range bind.files {
			target := mount + "/" + path.Base(path.Clean(file.Path))
			// Never truncate: a file that turned up between the probe and now is
			// the real one, and an empty placeholder over it would be data loss.
			// umask 077 so a placeholder for a secret is not born world-readable.
			script.WriteString("[ -e " + shQuote(target) + " ] || (umask 077; : > " + shQuote(target) + "); ")
			script.WriteString(ownerAndModeCommands(file, target))
		}
	}
	return script.String()
}

// ownerAndModeCommands gives target the owner and mode the backup recorded. One
// that does not parse produces no command at all rather than a guess.
func ownerAndModeCommands(spec HostPathSpec, target string) string {
	commands := ""
	if ownerRe.MatchString(spec.Owner) {
		commands += "chown " + spec.Owner + " " + shQuote(target) + "; "
	}
	if modeRe.MatchString(spec.Mode) {
		commands += "chmod " + spec.Mode + " " + shQuote(target) + "; "
	}
	return commands
}

// ensureHostPathBatch runs one sidecar that is given the batch's binds.
func ensureHostPathBatch(ctx context.Context, c *client.Client, batch []hostEnsureBind) error {
	binds := make([]string, 0, len(batch))
	for i, bind := range batch {
		// Docker creates a missing source with mkdir -p when the helper starts:
		// that is what makes a directory, and on a fresh host the folder a file
		// goes in — the same behaviour the stack reconstruction already relies on.
		binds = append(binds, bind.source+":"+hostEnsureMountPrefix+strconv.Itoa(i))
	}
	created, err := c.ContainerCreate(ctx,
		&container.Config{Image: sidecarRef(), Cmd: []string{"sleep", "180"}, Labels: sidecarLabels()},
		confineHelper(&container.HostConfig{Binds: binds}), nil, nil, "")
	if err != nil {
		return fmt.Errorf("bind-source sidecar create: %w", err)
	}
	defer removeContainer(c, created.ID)
	if err := c.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		return fmt.Errorf("bind-source sidecar start: %w", err)
	}
	script := hostEnsureScript(batch)
	if script == "" {
		return nil
	}
	if _, err := ExecCapture(ctx, c, created.ID, []string{"sh", "-c", script}); err != nil {
		return fmt.Errorf("creating bind mount sources: %w", err)
	}
	return nil
}
