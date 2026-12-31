package dockercli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
)

// FindContainerByName returns the id of a container with the exact name (any
// state) and whether one exists. Docker reports names with a leading "/".
// Restore uses this because a backup manifest stores the container's *old* id,
// which is stale once the container has been recreated (new id, same name).
func FindContainerByName(ctx context.Context, c *client.Client, name string) (string, bool) {
	list, err := c.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return "", false
	}
	for _, ct := range list {
		for _, n := range ct.Names {
			if strings.TrimPrefix(n, "/") == name {
				return ct.ID, true
			}
		}
	}
	return "", false
}

// ErrNothingReplaced says a recreate failed without replacing anything: an existing
// container of that name is still there, under that name, and was never stopped.
var ErrNothingReplaced = errors.New("nothing was replaced")

// While its replacement is created, an existing container goes by its name plus
// this suffix and the start of its id.
const (
	priorHoldingSuffix = "-dockback-prior-"
	priorIDChars       = 12
	priorCleanupWindow = time.Minute
)

// RestorePriorName gives a container set aside by a recreate its name back, when
// the process died before finishing and nothing has taken the name since. It
// reports whether it did.
func RestorePriorName(ctx context.Context, c *client.Client, name string) bool {
	if _, taken := FindContainerByName(ctx, c, name); taken {
		return false
	}
	list, err := c.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return false
	}
	for _, ct := range list {
		for _, n := range ct.Names {
			if strings.HasPrefix(strings.TrimPrefix(n, "/"), name+priorHoldingSuffix) {
				return c.ContainerRename(ctx, ct.ID, name) == nil
			}
		}
	}
	return false
}

// putPriorBack and removePrior get their own context: they finish what a recreate
// started, including one the operator has just canceled.
func putPriorBack(c *client.Client, priorID, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), priorCleanupWindow)
	defer cancel()
	return c.ContainerRename(ctx, priorID, name)
}

func removePrior(c *client.Client, priorID, holdingName string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), priorCleanupWindow)
	defer cancel()
	if err := c.ContainerRemove(ctx, priorID, container.RemoveOptions{Force: true}); err != nil {
		return []string{fmt.Sprintf("the container this one replaced could not be removed (%v) — it is still there as %q, and may hold ports this one needs", err, holdingName)}
	}
	return nil
}

// cloneNetworkMode gives a copy no network at all, the same as a drill. A private
// bridge would still reach the host through its gateway, and the host's published
// ports with it; a copy holds the original's credentials and must not be able to
// use them.
const cloneNetworkMode = container.NetworkMode("none")

// cloneDefaultCapabilities are the capabilities Docker grants unless told not to.
// An original that dropped them all and added some of these back still runs that
// way; anything beyond them is a host power a copy does not get.
var cloneDefaultCapabilities = map[string]bool{
	"AUDIT_WRITE": true, "CHOWN": true, "DAC_OVERRIDE": true, "FOWNER": true, "FSETID": true,
	"KILL": true, "MKNOD": true, "NET_BIND_SERVICE": true, "NET_RAW": true, "SETFCAP": true,
	"SETGID": true, "SETPCAP": true, "SETUID": true, "SYS_CHROOT": true,
}

// noNewPrivilegesOption prefixes the one security option a copy keeps: it only
// tightens. The rest, such as seccomp=unconfined, can only loosen the defaults.
const noNewPrivilegesOption = "no-new-privileges"

// RemoveCloneContainer force-removes a throwaway clone container AND its anonymous
// volumes (F62 standby rehearsal teardown). The isolated clone's mounts are all
// fresh anonymous volumes (stripForClone), so RemoveVolumes cleans them up leaving
// zero residue.
func RemoveCloneContainer(ctx context.Context, c *client.Client, id string) error {
	return c.ContainerRemove(ctx, id, container.RemoveOptions{Force: true, RemoveVolumes: true})
}

// CloneOptions, when non-nil, makes RecreateContainer build an ISOLATED clone
// instead of restoring in place (F10): a NEW name, fresh EMPTY volumes (never the
// original's data), no published host ports, no host powers and no network. This
// brings a backup up ALONGSIDE the live container (to inspect data or test an
// upgrade) without touching it.
type CloneOptions struct {
	NewName string // the clone's container name (required in clone mode)
	// Labels are set on the created clone, on top of whatever survived the strip
	// (F219). Used to stamp a test clone with its expiry so the reaper can find
	// it later — the container itself carries its own lifetime, so nothing is
	// lost if the control plane is restarted or restored from a backup.
	Labels map[string]string
}

// RecreateContainer rebuilds a container from its saved `docker inspect` JSON
// (full disaster recovery — PLAN §4.8/§9). It re-pulls the image, ensures any
// custom networks exist, recreates the container with the original config
// (ports, env, binds, named volumes, healthcheck, restart policy, user,
// command, etc.), reconnects extra networks, and returns the new container ID.
// Docker auto-creates missing bind-mount host directories on create/start; the
// caller restores the data afterward. When clone is non-nil it instead builds an
// isolated copy under clone.NewName (F10).
// nets carries the recorded network topology (F89). Empty for a legacy backup,
// in which case missing networks are created as plain bridges exactly as before.
// Returned warnings name anything that could not be honored, for the restore log.
//
// allowDifferentImage lets the recreate run the tag's current image when the
// recorded one cannot be provided; without it that is refused, before anything
// is removed (see provideRecordedImage).
//
// An existing container of the name is only set aside until its replacement
// exists and is on every network the saved container was on, and keeps running
// meanwhile. Any failure before that returns ErrNothingReplaced with the
// original back under its own name; a replacement that was created by then is
// removed again (see confirmNetworks).
func RecreateContainer(ctx context.Context, c *client.Client, inspectJSON []byte, imageDigest string, clone *CloneOptions, nets []NetworkSpec, allowDifferentImage bool) (newID, newName string, warnings []string, err error) {
	priorID, priorName, priorHoldingName := "", "", ""
	defer func() {
		if err == nil {
			if priorID != "" {
				warnings = append(warnings, removePrior(c, priorID, priorHoldingName)...)
			}
			return
		}
		if priorID != "" {
			if rerr := putPriorBack(c, priorID, priorName); rerr != nil {
				err = fmt.Errorf("%w — and the original container could not be given its name back (%v), so it is still there as %q", err, rerr, priorHoldingName)
				return
			}
		}
		err = fmt.Errorf("%w: %w", ErrNothingReplaced, err)
	}()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	var insp types.ContainerJSON
	if err := json.Unmarshal(inspectJSON, &insp); err != nil {
		return "", "", warnings, fmt.Errorf("parsing saved container config: %w", err)
	}
	if insp.Config == nil || insp.HostConfig == nil {
		return "", "", warnings, errors.New("backup manifest has no container config to recreate from")
	}
	name := strings.TrimPrefix(insp.Name, "/")
	isolate := false
	if clone != nil && clone.NewName != "" {
		name = clone.NewName
		isolate = true
	}

	// What the host held before the image is provided: a clone may only give
	// back an image that was not here under any name (FIX-059).
	var heldBefore map[string]bool
	heldKnown := false
	if isolate {
		heldBefore, heldKnown = imagesOnHost(ctx, c)
	}
	// The image first: a recreate refused for want of the recorded image must
	// leave the existing container where it is.
	chosen, pulled, imageWarning, err := provideRecordedImage(ctx, c, insp.Image, imageDigest, insp.Config.Image, allowDifferentImage)
	if err != nil {
		return "", "", warnings, fmt.Errorf("providing image for %q: %w", name, err)
	}
	if imageWarning != "" {
		warnings = append(warnings, imageWarning)
	}
	insp.Config.Image = chosen
	// #36: only a clone can give an image back — a real restore's image belongs
	// to the container it recreates and is never anybody's to reclaim.
	fetchedForClone := isolate && pulled && heldKnown

	// Set aside any existing container with this name (e.g. a corrupted or stale
	// one from a prior deploy) so ContainerCreate doesn't fail with a name
	// conflict ("name ... is already in use"). Never for a clone: whatever holds
	// its name is not its own, and the create's conflict is the atomic refusal.
	if !isolate {
		if existing, ok := FindContainerByName(ctx, c, name); ok {
			holdingName := name + priorHoldingSuffix + existing[:min(priorIDChars, len(existing))]
			if rerr := c.ContainerRename(ctx, existing, holdingName); rerr != nil {
				return "", "", warnings, fmt.Errorf("setting aside the existing container %q: %w", name, rerr)
			}
			priorID, priorName, priorHoldingName = existing, name, holdingName
		}
	}

	// F89: recorded network topology, keyed by name. Empty for a legacy backup —
	// specFor then returns a bare spec and behaviour is exactly as it was.
	specByName := map[string]NetworkSpec{}
	for _, n := range nets {
		specByName[n.Name] = n
	}
	specFor := func(name string) NetworkSpec {
		if s, ok := specByName[name]; ok {
			return s
		}
		return NetworkSpec{Name: name}
	}

	// A hostname Docker derived from the OLD container's id is not a choice, and
	// replaying it pins the new container to a name matching a container that no
	// longer exists — one that nothing on the network resolves, and that the
	// application's own siblings cannot reach it by. Blanked, Docker derives a
	// fresh one from the new id, which is what would have happened originally.
	//
	// This runs before the network aliases are built, so the stale name is not
	// advertised as an alias either (see cleanAliases).
	if DerivedHostname(insp.Config.Hostname, insp.ID) {
		insp.Config.Hostname = ""
	}

	// Isolated clone: strip the spec down to fresh volumes, no ports, no host powers
	// and no network — so it can't touch the original's data, clash on a host port,
	// shadow the live stack's DNS, or act on anything outside itself.
	if isolate {
		stripForClone(&insp)
		applyCloneLabels(&insp, clone.Labels)
		// #36: a clone that had to FETCH its image records which one, on itself.
		// The label rather than a database row for the same reason the expiry is a
		// label: the thing to clean up is on the host, and the record of what has
		// to survive the control plane being restarted or replaced.
		if fetchedForClone {
			stampClonePulledImage(ctx, c, &insp, chosen, heldBefore)
		}
		resp, cerr := c.ContainerCreate(ctx, insp.Config, insp.HostConfig, nil, nil, name)
		if cerr != nil {
			return "", "", warnings, fmt.Errorf("creating clone %q: %w", name, cerr)
		}
		return resp.ID, name, warnings, nil
	}

	// Ensure the primary network (NetworkMode) exists before create.
	primary := string(insp.HostConfig.NetworkMode)
	if isCustomNetwork(primary) {
		warnings = append(warnings, ensureNetworkSpec(ctx, c, specFor(primary))...)
	}

	// Attach the primary network WITH its original aliases at create time, so
	// inter-service DNS (e.g. paper-db, nextcloudredis) keeps resolving after a
	// stack restore.
	var netCfg *network.NetworkingConfig
	if insp.NetworkSettings != nil {
		if ep, ok := insp.NetworkSettings.Networks[primary]; ok && ep != nil {
			es := &network.EndpointSettings{Aliases: cleanAliases(ep.Aliases, insp.Config.Hostname)}
			// F89: restore the STATIC address the container was pinned to. Without
			// this a service referenced by IP comes back on a random one.
			if ipam := endpointIPAM(specFor(primary)); ipam != nil {
				es.IPAMConfig = ipam
			}
			netCfg = &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{primary: es}}
		}
	}
	resp, err := c.ContainerCreate(ctx, insp.Config, insp.HostConfig, netCfg, nil, name)
	if err != nil && netCfg != nil {
		// Some daemons reject create-time endpoints for certain net modes; retry
		// letting HostConfig.NetworkMode drive, then connect with aliases below.
		netCfg = nil
		resp, err = c.ContainerCreate(ctx, insp.Config, insp.HostConfig, nil, nil, name)
	}
	// F178: the logging driver must not cost you the restore.
	//
	// A container is recreated with the driver it was captured with, and a target
	// host that cannot provide it — a plugin that is not installed there, a name
	// this daemon does not know — refuses to create the container at all. In a
	// stack restore that ends the whole run at whichever service hits it first.
	//
	// That trade is wrong in an obvious direction. A logging driver decides where
	// this container's stdout is written; it has nothing to do with its data, and
	// the daemon's default works everywhere. So: drop it, retry, and say plainly
	// what was dropped and what to do about it. A running container with default
	// logging beats a stack that would not come back.
	if err != nil && logDriverUnavailable(err) {
		captured := insp.HostConfig.LogConfig.Type
		// Two fallbacks, because there are two ways this fails and they need
		// different answers.
		//
		// If the container was captured WITH a driver this host lacks, clearing it
		// hands the choice to the daemon's default, which is the closest thing to
		// what the host itself wants.
		//
		// If that also fails — or if nothing was captured at all — then the
		// DAEMON'S OWN DEFAULT is the broken one, and deferring to it again cannot
		// work. json-file is named explicitly at that point: it is built into
		// every daemon, needs no plugin, and is what an operator expects to find
		// when `docker logs` still works.
		attempts := []struct {
			cfg  container.LogConfig
			note string
		}{}
		if captured != "" {
			attempts = append(attempts, struct {
				cfg  container.LogConfig
				note string
			}{container.LogConfig{}, fmt.Sprintf(
				"this container was captured using the %q logging driver, which this host cannot provide — it was recreated with the daemon's default logging instead. "+
					"Its data is unaffected and nothing else changed. Install that driver here and recreate the container if its logs need to keep going to the same place.", captured)})
		}
		attempts = append(attempts, struct {
			cfg  container.LogConfig
			note string
		}{container.LogConfig{Type: "json-file"}, fmt.Sprintf(
			"this host's DAEMON could not provide a logging driver for this container (captured driver: %s), so it was recreated with json-file logging explicitly. "+
				"That points at the daemon's own log-driver setting on this machine — check the \"log-driver\" entry in /etc/docker/daemon.json. "+
				"Its data is unaffected and nothing else changed.", quotedOrNone(captured))})

		for _, a := range attempts {
			insp.HostConfig.LogConfig = a.cfg
			resp, err = c.ContainerCreate(ctx, insp.Config, insp.HostConfig, netCfg, nil, name)
			if err != nil && netCfg != nil {
				netCfg = nil
				resp, err = c.ContainerCreate(ctx, insp.Config, insp.HostConfig, nil, nil, name)
			}
			if err == nil {
				warnings = append(warnings, a.note)
				break
			}
			if !logDriverUnavailable(err) {
				break // a different problem now; report that one, not this one
			}
		}
	}
	if err != nil {
		return "", "", warnings, fmt.Errorf("creating container %q: %w", name, err)
	}

	// DBC-006: the networks the primary did not bring with it, and then proof of
	// all of them. Until that holds, the original keeps its claim on the name.
	endpoints := recordedEndpoints(&insp, specFor)
	joinedAtCreate := func(endpoint recordedEndpoint) bool { return netCfg != nil && endpoint.network == primary }
	attachWarnings, refusals := attachRecordedNetworks(ctx, c, resp.ID, slices.DeleteFunc(slices.Clone(endpoints), joinedAtCreate))
	warnings = append(warnings, attachWarnings...)
	confirmWarnings, err := confirmNetworks(ctx, c, resp.ID, endpoints, refusals)
	warnings = append(warnings, confirmWarnings...)
	if err != nil {
		return "", "", warnings, discardReplacement(c, resp.ID, fmt.Errorf("the container created for %q cannot take its place — %w", name, err))
	}
	return resp.ID, name, warnings, nil
}

// recordedEndpoint is one network the saved container was on, with the aliases and
// the address the backup recorded for its place there.
type recordedEndpoint struct {
	network string
	spec    NetworkSpec
	aliases []string
}

// settings is what a daemon is asked for when it attaches the endpoint. Without
// pinAddress the recorded address is left out, for the attempt after a refused one.
func (e recordedEndpoint) settings(pinAddress bool) *network.EndpointSettings {
	settings := &network.EndpointSettings{Aliases: e.aliases}
	if pinAddress {
		settings.IPAMConfig = endpointIPAM(e.spec)
	}
	return settings
}

// recordedEndpoints lists the networks a saved container was on, in name order.
// Pure.
func recordedEndpoints(insp *types.ContainerJSON, specFor func(string) NetworkSpec) []recordedEndpoint {
	if insp.NetworkSettings == nil {
		return nil
	}
	names := slices.Sorted(maps.Keys(insp.NetworkSettings.Networks))
	endpoints := make([]recordedEndpoint, 0, len(names))
	for _, name := range names {
		endpoint := recordedEndpoint{network: name, spec: specFor(name)}
		if recorded := insp.NetworkSettings.Networks[name]; recorded != nil {
			endpoint.aliases = cleanAliases(recorded.Aliases, insp.Config.Hostname)
		}
		endpoints = append(endpoints, endpoint)
	}
	return endpoints
}

// attachRecordedNetworks puts a created container on each of endpoints, creating a
// network that is not there first. It returns what it had to give up, and the
// daemon's refusal for every network it could not attach.
func attachRecordedNetworks(ctx context.Context, c *client.Client, containerID string, endpoints []recordedEndpoint) (warnings []string, refusals map[string]error) {
	refusals = map[string]error{}
	for _, endpoint := range endpoints {
		warnings = append(warnings, ensureNetworkSpec(ctx, c, endpoint.spec)...)
		warning, refusal := attachEndpoint(ctx, c, containerID, endpoint)
		if warning != "" {
			warnings = append(warnings, warning)
		}
		if refusal != nil {
			refusals[endpoint.network] = refusal
		}
	}
	return warnings, refusals
}

// attachEndpoint puts a created container on one recorded network. There is one
// fallback, for an address this host will not give (taken, or outside the subnet
// the network has here): the container joins without it, and the warning says so,
// because a service addressed by IP will not work until that is corrected. Any
// other refusal is returned as it is.
func attachEndpoint(ctx context.Context, c *client.Client, containerID string, endpoint recordedEndpoint) (warning string, refusal error) {
	pinned := endpoint.settings(true)
	refusal = c.NetworkConnect(ctx, endpoint.network, containerID, pinned)
	if refusal == nil || pinned.IPAMConfig == nil {
		return "", refusal
	}
	addressRefusal := refusal
	if refusal = c.NetworkConnect(ctx, endpoint.network, containerID, endpoint.settings(false)); refusal != nil {
		return "", fmt.Errorf("%w; its recorded address was refused first: %v", refusal, addressRefusal)
	}
	return fmt.Sprintf("could not reattach %s at %s (%v) — connected with a dynamic address instead", endpoint.network, endpoint.spec.IPv4, addressRefusal), nil
}

// confirmNetworks holds a recreated container to the networks the saved one was
// on. What a daemon answers to an attachment is not what the container ends up
// with: one that has not started yet is given a network the daemon cannot find
// without complaint, and fails on it only when it starts. So the daemon is asked
// what the container is on, and whether each of those networks is there.
//
// The error names every network the container is not on, or that does not exist.
// A warning is a network it is on without what the backup recorded for it.
func confirmNetworks(ctx context.Context, c *client.Client, containerID string, endpoints []recordedEndpoint, refusals map[string]error) (warnings []string, err error) {
	if len(endpoints) == 0 {
		return nil, nil
	}
	created, err := c.ContainerInspect(ctx, containerID)
	if err != nil {
		return nil, fmt.Errorf("its networks could not be confirmed: %w", err)
	}
	attached := map[string]*network.EndpointSettings{}
	if created.NetworkSettings != nil {
		attached = created.NetworkSettings.Networks
	}
	var missing []string
	for _, endpoint := range endpoints {
		_, isAttached := attached[endpoint.network]
		warning, problem := endpointStanding(ctx, c, endpoint, isAttached, refusals[endpoint.network])
		if warning != "" {
			warnings = append(warnings, warning)
		}
		if problem != "" {
			missing = append(missing, fmt.Sprintf("%s (%s)", endpoint.network, problem))
		}
	}
	if len(missing) > 0 {
		return warnings, fmt.Errorf("it is not on every network the original was on: %s", strings.Join(missing, "; "))
	}
	return warnings, nil
}

// endpointStanding says where one recorded network stands for a recreated
// container: missing, with why (problem); joined without what was recorded for it
// (warning); or as recorded, with nothing to say.
func endpointStanding(ctx context.Context, c *client.Client, endpoint recordedEndpoint, attached bool, refusal error) (warning, problem string) {
	if !attached && refusal != nil {
		return "", refusal.Error()
	}
	if !attached {
		return "", "the daemon accepted the attachment, but the container is not on it"
	}
	if unavailable := networkUnavailable(ctx, c, endpoint.network); unavailable != "" {
		return "", unavailable
	}
	if refusal == nil {
		return "", ""
	}
	return joinedByModeOnlyWarning(endpoint, refusal), ""
}

// networkUnavailable says why a container cannot count on a network, or "" when
// the daemon has it. Docker's built-in networks are on every host.
func networkUnavailable(ctx context.Context, c *client.Client, name string) string {
	if !isCustomNetwork(name) {
		return ""
	}
	if _, err := c.NetworkInspect(ctx, name, network.InspectOptions{}); err != nil {
		return fmt.Sprintf("the daemon cannot show this network, so the container could not start on it: %v", err)
	}
	return ""
}

// joinedByModeOnlyWarning words a network the container is on through its network
// mode alone, after the daemon refused to attach it with what the backup recorded.
// With nothing recorded for it nothing was lost, and there is nothing to say.
func joinedByModeOnlyWarning(endpoint recordedEndpoint, refusal error) string {
	var lost []string
	if len(endpoint.aliases) > 0 {
		lost = append(lost, "aliases "+strings.Join(endpoint.aliases, ", "))
	}
	if endpointIPAM(endpoint.spec) != nil {
		lost = append(lost, "static address")
	}
	if len(lost) == 0 {
		return ""
	}
	return fmt.Sprintf("%s: the container is on this network through its network mode only — the daemon refused to apply its recorded %s (%v)",
		endpoint.network, strings.Join(lost, " and "), refusal)
}

// discardReplacement removes a container that was created to replace another and
// cannot, so the name is free for the original again. It was never started. Its
// volumes are left alone: the named ones are the original's too. It gets its own
// context for the reason putPriorBack does.
func discardReplacement(c *client.Client, replacementID string, cause error) error {
	ctx, cancel := context.WithTimeout(context.Background(), priorCleanupWindow)
	defer cancel()
	if err := c.ContainerRemove(ctx, replacementID, container.RemoveOptions{Force: true}); err != nil {
		return fmt.Errorf("%w — and it could not be removed (%v)", cause, err)
	}
	return cause
}

// quotedOrNone renders a captured logging driver for a message, distinguishing
// "the container asked for this and it is missing" from "the container asked for
// nothing and the daemon's own default is what broke".
func quotedOrNone(driver string) string {
	if strings.TrimSpace(driver) == "" {
		return "none recorded, so the daemon's default was used"
	}
	return strconv.Quote(driver)
}

// logDriverUnavailable reports whether a create failed because the target daemon
// cannot provide the container's logging driver (F178).
//
// Matched on the daemon's message, because the API returns a plain 400 with no
// machine-readable code for this. Deliberately narrow: it gates a RETRY that
// silently changes where logs go, so anything it does not clearly recognise is
// left to fail with the original error rather than quietly reconfigured.
func logDriverUnavailable(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "logging plugin"): // "error looking up logging plugin X: plugin X not found"
		return true
	case strings.Contains(msg, "no log driver named"): // "logger: no log driver named 'X' is registered"
		return true
	case strings.Contains(msg, "error creating logger"):
		return true
	case strings.Contains(msg, "log driver") && strings.Contains(msg, "not "):
		return true // "log driver X is not supported / not found / not registered"
	}
	return false
}

// stripForClone rewrites an inspected container spec so recreating it produces an
// ISOLATED clone that can never touch the original's data or ports (F10): every
// mount destination becomes a FRESH anonymous volume (the original named volumes
// and host binds are dropped, so a restore fills the CLONE's own volumes, not the
// live container's), and its host configuration is rebuilt from cloneHostConfig,
// so ports, restart policy, links, host powers and network are not carried over.
func stripForClone(insp *types.ContainerJSON) {
	// Fresh empty volume at every original mount destination; drop all real
	// volume/bind sources so nothing points at the live container's data.
	if insp.Config.Volumes == nil {
		insp.Config.Volumes = map[string]struct{}{}
	}
	for _, m := range insp.Mounts {
		if m.Destination != "" {
			insp.Config.Volumes[m.Destination] = struct{}{}
		}
	}
	insp.HostConfig = cloneHostConfig(insp.HostConfig)
	// F219: and drop the labels that make this container SOMEONE ELSE.
	//
	// A clone inherited the original's compose identity, so Docker, and DockBack
	// reading Docker, saw a second member of the live stack: it appeared in the
	// stack's service list, counted as a member with no backup of its own, and
	// was a candidate for the next app-consistent stack backup. It inherited the
	// dockback.* policy labels too, which is how a throwaway copy acquires a
	// backup schedule.
	//
	// Neither is what "an isolated copy" means. This is the same job the rest of
	// this function does — no shared data, no shared ports, no shared network —
	// applied to identity, which is the one that leaks into the control plane
	// rather than into the host.
	for k := range insp.Config.Labels {
		if claimsIdentity(k) {
			delete(insp.Config.Labels, k)
		}
	}
}

// The label namespaces that say who a container is: its place in a compose
// project, and the backup policy its owner declared for it.
const (
	composeLabelNamespace = "com.docker.compose."
	policyLabelNamespace  = "dockback."
)

// claimsIdentity reports whether a label makes its container somebody. A
// container DockBack makes for its own use (a clone, a drill's throwaway) must
// not carry one.
func claimsIdentity(label string) bool {
	return strings.HasPrefix(label, composeLabelNamespace) || strings.HasPrefix(label, policyLabelNamespace)
}

// cloneHostConfig builds a copy's host configuration from an allowlist: only what
// limits the container, or what an application needs to start, comes across. A
// host power this code has never heard of therefore stays behind, which removing
// known risks from the original could not promise.
func cloneHostConfig(original *container.HostConfig) *container.HostConfig {
	return &container.HostConfig{
		NetworkMode: cloneNetworkMode,
		// Don't restart-loop a clone that can't reach its (absent) dependencies.
		RestartPolicy:  container.RestartPolicy{Name: "no"},
		CapDrop:        original.CapDrop,
		CapAdd:         defaultCapabilitiesIn(original.CapAdd),
		SecurityOpt:    tighteningSecurityOptions(original.SecurityOpt),
		GroupAdd:       original.GroupAdd,
		ReadonlyRootfs: original.ReadonlyRootfs,
		Tmpfs:          original.Tmpfs,
		ShmSize:        original.ShmSize,
		Init:           original.Init,
		Resources: container.Resources{
			Memory:            original.Memory,
			MemorySwap:        original.MemorySwap,
			MemoryReservation: original.MemoryReservation,
			NanoCPUs:          original.NanoCPUs,
			CPUShares:         original.CPUShares,
			CPUPeriod:         original.CPUPeriod,
			CPUQuota:          original.CPUQuota,
			PidsLimit:         original.PidsLimit,
			Ulimits:           original.Ulimits,
		},
	}
}

func capabilityName(capability string) string {
	return strings.TrimPrefix(strings.ToUpper(capability), "CAP_")
}

func defaultCapabilitiesIn(added []string) []string {
	var kept []string
	for _, capability := range added {
		if cloneDefaultCapabilities[capabilityName(capability)] {
			kept = append(kept, capability)
		}
	}
	return kept
}

func tighteningSecurityOptions(options []string) []string {
	var kept []string
	for _, option := range options {
		if strings.HasPrefix(option, noNewPrivilegesOption) {
			kept = append(kept, option)
		}
	}
	return kept
}

// sharesNamespace reports a namespace mode that reaches outside the container,
// the host's or another container's.
func sharesNamespace(mode string) bool {
	return mode == "host" || strings.HasPrefix(mode, "container:")
}

// CloneSandboxRemovals names the host powers the original had and a copy of it
// will not, from the saved inspect. A copy that fails without one of them says
// nothing about the backup, so the operator has to be told. Empty when the saved
// config cannot be read: the copy is sandboxed either way.
func CloneSandboxRemovals(inspectJSON []byte) []string {
	var insp types.ContainerJSON
	if err := json.Unmarshal(inspectJSON, &insp); err != nil || insp.ContainerJSONBase == nil || insp.HostConfig == nil {
		return nil
	}
	hc := insp.HostConfig
	var removed []string
	if hc.Privileged {
		removed = append(removed, "privileged mode")
	}
	var capabilities []string
	for _, capability := range hc.CapAdd {
		if !cloneDefaultCapabilities[capabilityName(capability)] {
			capabilities = append(capabilities, capabilityName(capability))
		}
	}
	if len(capabilities) > 0 {
		removed = append(removed, "capabilities "+strings.Join(capabilities, ", "))
	}
	for _, device := range hc.Devices {
		removed = append(removed, "device "+device.PathOnHost)
	}
	if len(hc.DeviceRequests) > 0 {
		removed = append(removed, "GPU access")
	}
	if hc.Runtime != "" && hc.Runtime != "runc" {
		removed = append(removed, "runtime "+hc.Runtime)
	}
	if sharesNamespace(string(hc.NetworkMode)) {
		removed = append(removed, "the host network")
	}
	if sharesNamespace(string(hc.PidMode)) {
		removed = append(removed, "the shared PID namespace")
	}
	if sharesNamespace(string(hc.IpcMode)) {
		removed = append(removed, "the shared IPC namespace")
	}
	return removed
}

// applyCloneLabels stamps caller-supplied labels onto the clone. Applied AFTER
// stripForClone, so a marker DockBack sets for itself can never be swept away by
// the strip above.
func applyCloneLabels(insp *types.ContainerJSON, labels map[string]string) {
	if len(labels) == 0 {
		return
	}
	if insp.Config.Labels == nil {
		insp.Config.Labels = map[string]string{}
	}
	for k, v := range labels {
		insp.Config.Labels[k] = v
	}
}

// ClonePulledImageLabel names the image a test clone had to pull, so the reaper
// can give it back when the clone goes (#36).
//
// The com.dockback.* namespace, like the expiry label beside it: bookkeeping
// DockBack writes for itself, not the user-facing policy namespace.
const ClonePulledImageLabel = "com.dockback.clone_pulled_image"

// ClonePulledImage reads the image id a clone recorded, empty when it pulled
// nothing — which is the ordinary case, since a clone usually runs beside the
// original whose image is already here.
func ClonePulledImage(labels map[string]string) string {
	return strings.TrimSpace(labels[ClonePulledImageLabel])
}

// stampClonePulledImage records the resolved image ID on the clone.
//
// By ID, because that is the only thing safe to remove later — untagging leaves
// the layers, which is #36 itself. An image whose id cannot be read is simply
// not recorded: without an id there is nothing to give back safely. Nor is one
// the host already held before this recreate, under any name (heldBefore): a
// pull that found it there fetched nothing, and the image is not the clone's.
func stampClonePulledImage(ctx context.Context, c *client.Client, insp *types.ContainerJSON, ref string, heldBefore map[string]bool) {
	img, _, err := c.ImageInspectWithRaw(ctx, ref)
	if err != nil || img.ID == "" || heldBefore[img.ID] {
		return
	}
	applyCloneLabels(insp, map[string]string{ClonePulledImageLabel: img.ID})
}

// ShortIDAlias reports whether an alias looks like a Docker container short id —
// exactly 12 lowercase hex characters.
//
// Docker auto-adds a container's short id as an alias, and a recreated container
// gets a NEW id, so a RECORDED one is always somebody else's. Matched by SHAPE
// rather than against one known id, because stale ids accumulate: the recorded
// inspect of a restored container carries the id it was restored FROM, the next
// restore preserves that and adds its own, and there is no list anywhere of the
// ones that came before.
//
// Known cost, accepted: an alias somebody chose that is coincidentally exactly
// 12 lowercase hex characters ("deadbeefcafe") is dropped too. Docker resolves
// such a name ambiguously against real short ids anyway, and no report in the
// evidence base has ever shown one.
func ShortIDAlias(a string) bool {
	if len(a) != 12 {
		return false
	}
	for _, r := range a {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// DerivedHostname reports whether a hostname is Docker's OWN default rather
// than one somebody chose.
//
// With no `hostname:` given, Docker uses the container id's first 12 characters.
// That value describes the container it was generated for and nothing else, so
// writing it back — into a reconstructed compose file, or into a recreated
// container's config — pins a name to an id the new container will not have.
//
// A deliberately-chosen hostname that happens to equal the short id is
// indistinguishable from the default and is treated as derived. That costs
// nothing: Docker gives the new container its own short id as its hostname
// either way.
//
// One definition, used by BOTH paths — the compose reconstruction and the
// recreate — because the two disagreeing about what counts as a chosen name is
// how a restored stack ends up resolvable by one route and not the other.
func DerivedHostname(hostname, containerID string) bool {
	return hostname == "" || (ShortIDAlias(hostname) && strings.HasPrefix(containerID, hostname))
}

// cleanAliases ensures the container hostname is resolvable and drops the
// auto-added short-id aliases, which name containers that no longer exist.
//
// The hostname is prepended and never filtered, deliberately. Docker's embedded
// DNS registers a container's hostname on every user-defined network — that is
// the whole mechanism the wikijs restore depended on — and RecreateContainer
// recreates with the recorded Config.Hostname, so the restored container really
// does answer to it. A short-id-shaped hostname needs no filtering here: the
// recreate has already blanked it (DerivedHostname), so this is only ever
// called with a name somebody chose.
func cleanAliases(aliases []string, hostname string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(a string) {
		if a != "" && !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	if hostname != "" {
		add(hostname)
	}
	for _, a := range aliases {
		if ShortIDAlias(a) {
			continue
		}
		add(a)
	}
	return out
}

func isCustomNetwork(n string) bool {
	switch n {
	case "", "default", "bridge", "host", "none":
		return false
	}
	return !strings.HasPrefix(n, "container:")
}

// endpointIPAM builds the endpoint address config for a recorded static
// assignment, or nil when the container had none (a dynamically-addressed
// container must stay dynamic — pinning a lease it never asked for would make it
// fail to restore the moment that address is in use).
func endpointIPAM(spec NetworkSpec) *network.EndpointIPAMConfig {
	if spec.IPv4 == "" && spec.IPv6 == "" {
		return nil
	}
	return &network.EndpointIPAMConfig{IPv4Address: spec.IPv4, IPv6Address: spec.IPv6}
}
