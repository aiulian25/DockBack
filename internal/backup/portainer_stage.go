package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"dockback/internal/dockercli"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
	"go.yaml.in/yaml/v3"
)

// Plan from both the archived Compose definition and the inspected mounts.
// Never guess where a relative bind, an anonymous volume or a substitution
// will land on a new Portainer checkout.
type stageCompose struct {
	Services map[string]struct {
		Volumes []yaml.Node `yaml:"volumes"`
		From    []string    `yaml:"volumes_from"`
		Extends any         `yaml:"extends"`
	} `yaml:"services"`
	Volumes map[string]struct {
		Name     string         `yaml:"name"`
		Driver   string         `yaml:"driver"`
		Options  map[string]any `yaml:"driver_opts"`
		External any            `yaml:"external"`
	} `yaml:"volumes"`
}

func stageMount(n yaml.Node) (string, string, error) {
	if n.Kind == yaml.ScalarNode {
		parts := strings.Split(n.Value, ":")
		if len(parts) == 2 || (len(parts) == 3 && (parts[2] == "rw" || parts[2] == "ro")) {
			return parts[0], parts[1], nil
		}
	} else {
		var v struct {
			Type, Source, Target string
			Volume               struct{ Subpath string }
		}
		if n.Decode(&v) == nil && ((v.Type == "volume" && !path.IsAbs(v.Source) && v.Volume.Subpath == "") || (v.Type == "bind" && path.IsAbs(v.Source))) {
			return v.Source, v.Target, nil
		}
	}
	return "", "", errors.New("expected a named volume or absolute host directory")
}

func (spec *stageCompose) mounts(project, service string, m *Manifest) ([]mount.Mount, error) {
	svc, ok := spec.Services[service]
	if !ok || svc.Extends != nil || len(svc.From) != 0 || m.AppExport != nil || embeddedDumpFor(m) != nil || IsWriteOnly(m) {
		return nil, errors.New("requires a self-contained service with local storage and file or standalone database backups")
	}
	if err := AtomicVolumeVerdict(m); err != nil {
		return nil, err
	}
	if len(svc.Volumes) != len(m.MountedVolumes)+len(m.MountedBinds) {
		return nil, errors.New("the saved mount list differs from Compose")
	}
	byPath := map[string]VolumeRef{}
	for _, v := range m.MountedVolumes {
		if v.Type != "volume" || !dockercli.ValidVolumeName(v.Name) || !path.IsAbs(v.Destination) || v.Destination == "/" || path.Clean(v.Destination) != v.Destination || (v.Driver != "" && v.Driver != "local") || len(v.Options) != 0 || len(v.OptionsRedacted) != 0 {
			return nil, errors.New("expected a plain local named volume")
		}
		byPath[v.Destination] = v
	}
	for _, v := range m.MountedBinds {
		if !stageDirectory(v) {
			return nil, errors.New("bind is not a supported absolute data directory")
		}
		byPath[v.Destination] = v
	}
	captured := map[string]bool{}
	for _, v := range m.Volumes {
		saved, ok := byPath[v.Destination]
		if !ok || v.Type != saved.Type || v.Name != saved.Name || (v.Type == "bind" && v.Source != saved.Source) {
			return nil, errors.New("captured data has no matching mount")
		}
		captured[v.Destination] = true
	}
	var mounts []mount.Mount
	for _, decl := range svc.Volumes {
		key, target, err := stageMount(decl)
		if err != nil {
			return nil, err
		}
		if !path.IsAbs(target) || path.Clean(target) != target || target == "/" || strings.ContainsAny(target, "$\\") {
			return nil, errors.New("unresolved mount target")
		}
		if !captured[target] && len(m.Databases) == 0 {
			return nil, fmt.Errorf("mount %s was not backed up", target)
		}
		if path.IsAbs(key) {
			ref, ok := byPath[target]
			if !ok || ref.Type != "bind" || ref.Source != key || strings.Contains(key, "$") || len(m.Databases) > 0 {
				return nil, errors.New("isolated recovery needs a captured application directory or a named database volume")
			}
			delete(byPath, target)
			mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: key, Target: target})
			continue
		}
		vol, ok := spec.Volumes[key]
		if !ok || !dockercli.ValidVolumeName(key) || vol.External != nil || (vol.Driver != "" && vol.Driver != "local") || len(vol.Options) != 0 {
			return nil, errors.New("expected a project-owned local named volume")
		}
		name := vol.Name
		if name == "" {
			name = project + "_" + key
		}
		ref, found := byPath[target]
		if !found || name != ref.Name || ref.Labels["com.docker.compose.project"] != project || ref.Labels["com.docker.compose.volume"] != key {
			return nil, fmt.Errorf("cannot verify ownership or mount path for volume %q", name)
		}
		delete(byPath, target)
		mounts = append(mounts, mount.Mount{Type: mount.TypeVolume, Source: name, Target: target, VolumeOptions: &mount.VolumeOptions{NoCopy: true}})
	}
	return mounts, nil
}

type stageTarget struct {
	member *stackService
	config *container.Config
	mounts []mount.Mount
}

func (e *Engine) prepareStage(ctx context.Context, cli *client.Client, spec *stageCompose, project string, m *stackService, opts StackRestoreOptions) (stageTarget, error) {
	t := stageTarget{member: m}
	man := m.man
	mounts, err := spec.mounts(project, m.service, man)
	if err != nil {
		return t, err
	}
	t.mounts = mounts
	raw, err := e.extractEntry(ctx, m.backup, opts.Source, "config/inspect.json")
	if err != nil {
		return t, err
	}
	var src types.ContainerJSON
	if json.Unmarshal(raw, &src) != nil || src.ContainerJSONBase == nil || src.Config == nil || src.Image == "" || len(src.Mounts) != len(mounts) {
		return t, errors.New("incomplete original container inspection")
	}
	if !stageMountsMatch(mounts, src.Mounts) {
		return t, errors.New("volume identity differs from the archived container")
	}
	if len(mounts) == 0 && len(man.Databases) == 0 {
		return t, nil
	}
	if _, err = e.resolveRestoreChain(m.backup, man); err != nil {
		return t, err
	}
	if err = e.guardRestoreCapacity(ctx, cli, m.backup, man, stackServiceRestoreOptions(m, man.NodeID, opts), false); err != nil {
		return t, err
	}
	if _, _, err = cli.ImageInspectWithRaw(ctx, src.Image); err != nil {
		if man.ImageTar != nil {
			err = e.loadImageTar(ctx, cli, m.backup, opts.Source)
		} else {
			err = dockercli.FetchStageImage(ctx, cli, man.ImageDigest)
		}
		if err != nil {
			return t, err
		}
		if _, _, err = cli.ImageInspectWithRaw(ctx, src.Image); err != nil {
			return t, errors.New("the original image ID is unavailable for isolated recovery")
		}
	}
	// An application is never started here. Only a standalone database can run
	// for its logical import, with no network, ports, restart policy or host binds.
	t.config = &container.Config{
		Image: src.Image, User: src.Config.User, Env: src.Config.Env,
		Entrypoint: src.Config.Entrypoint, Cmd: src.Config.Cmd, WorkingDir: src.Config.WorkingDir,
		Healthcheck: &container.HealthConfig{Test: []string{"NONE"}},
		Labels:      map[string]string{"dockback.restore.stage": m.backup.ID},
	}
	if len(man.Databases) > 0 {
		data := dockercli.DatabaseDataDir(man.Databases[0].Engine, src.Config.Env)
		if data == "" || !path.IsAbs(data) || path.Clean(data) != data || len(mounts) != 1 || (data != mounts[0].Target && !strings.HasPrefix(data, mounts[0].Target+"/")) {
			return t, errors.New("isolated database import requires one verified data volume")
		}
	}
	return t, nil
}

// Refuse even stopped consumers. Their data may be authoritative and the
// original compose project might have been replaced under a different name.
func checkStageVolumes(ctx context.Context, cli *client.Client, targets []stageTarget, requirePresent bool) error {
	users, err := cli.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return err
	}
	for _, t := range targets {
		for _, v := range t.member.man.MountedBinds {
			if requirePresent {
				kinds, probeErr := dockercli.ProbeHostPaths(ctx, cli, []string{v.Source})
				if probeErr != nil || kinds[v.Source] != dockercli.HostPathDir {
					return fmt.Errorf("restored host directory %s is no longer available", v.Source)
				}
			}
			for _, c := range users {
				for _, a := range c.Mounts {
					if a.Type == mount.TypeBind && stageOverlaps(a.Source, v.Source) {
						return fmt.Errorf("host directory %s is attached to another container", v.Source)
					}
				}
			}
		}
		for _, v := range t.member.man.MountedVolumes {
			for _, c := range users {
				for _, a := range c.Mounts {
					if a.Name == v.Name {
						return fmt.Errorf("volume %s is still attached to another container", v.Name)
					}
				}
			}
			actual, err := cli.VolumeInspect(ctx, v.Name)
			if !requirePresent && client.IsErrNotFound(err) {
				continue
			}
			if err != nil {
				return err
			}
			if actual.Driver != "local" || len(actual.Options) != 0 || actual.Labels["com.docker.compose.project"] != v.Labels["com.docker.compose.project"] || actual.Labels["com.docker.compose.volume"] != v.Labels["com.docker.compose.volume"] {
				return fmt.Errorf("existing volume %s has a different owner or driver", v.Name)
			}
		}
	}
	return nil
}

func (e *Engine) stagePortainer(ctx context.Context, cli *client.Client, saved portainerPayload, members map[string]*stackService, opts StackRestoreOptions) error {
	var spec stageCompose
	if yaml.Unmarshal([]byte(saved.StackFileContent), &spec) != nil {
		return errors.New("cannot resolve the Compose mount layout")
	}
	var targets []stageTarget
	seen := map[string]bool{}
	for _, m := range topoOrder(members) {
		t, err := e.prepareStage(ctx, cli, &spec, saved.Name, m, opts)
		if err != nil {
			return fmt.Errorf("%s: %w", m.service, err)
		}
		for _, v := range t.mounts {
			if v.Type == mount.TypeBind {
				for prev := range seen {
					if path.IsAbs(prev) && stageOverlaps(prev, v.Source) {
						return errors.New("overlapping host directories need a coordinated restore")
					}
				}
			}
			if seen[v.Source] {
				return fmt.Errorf("shared volume %s needs a coordinated restore", v.Source)
			}
			seen[v.Source] = true
		}
		targets = append(targets, t)
	}
	if err := checkStageVolumes(ctx, cli, targets, false); err != nil {
		return err
	}
	// Capture every existing volume before the first write. A manual rollback
	// remains possible even if Portainer itself is unavailable after staging.
	for _, t := range targets {
		for _, v := range t.member.man.MountedBinds {
			kinds, err := dockercli.ProbeHostPaths(ctx, cli, []string{v.Source})
			if err != nil {
				return err
			}
			switch kinds[v.Source] {
			case dockercli.HostPathDir:
				if err = e.snapshotStageBind(ctx, cli, t.member, v); err != nil {
					return fmt.Errorf("directory safety snapshot: %w", err)
				}
			case dockercli.HostPathMissing:
				if err = dockercli.EnsureHostPaths(ctx, cli, []dockercli.HostPathSpec{{Path: v.Source, Kind: v.Kind, Owner: v.Owner, Mode: v.Mode}}); err != nil {
					return err
				}
			default:
				return fmt.Errorf("cannot verify directory %s", v.Source)
			}
		}
		for _, v := range t.mounts {
			if v.Type != mount.TypeVolume {
				continue
			}
			if err := e.snapshotVolumeBeforeOverwrite(ctx, cli, t.member.backup, v.Source, RestoreOptions{NodeID: t.member.man.NodeID, Snapshot: true}); err != nil {
				return err
			}
		}
	}
	if err := checkStageVolumes(ctx, cli, targets, false); err != nil {
		return err
	}
	for _, t := range targets {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if t.config == nil {
			continue
		}
		e.logf("stack:"+saved.Name, "INFO", "Restoring %s before Portainer deployment", t.member.service)
		if err := e.stageMember(ctx, cli, t, opts); err != nil {
			return fmt.Errorf("%s: %w", t.member.service, err)
		}
	}
	return checkStageVolumes(ctx, cli, targets, true)
}

func (e *Engine) stageMember(ctx context.Context, cli *client.Client, t stageTarget, opts StackRestoreOptions) (err error) {
	m := t.member
	for _, v := range m.man.MountedVolumes {
		if err = dockercli.EnsureVolume(ctx, cli, v.Name, "local", nil, v.Labels); err != nil {
			return err
		}
	}
	host := &container.HostConfig{NetworkMode: "none", Mounts: t.mounts, SecurityOpt: []string{"no-new-privileges"}}
	response, err := cli.ContainerCreate(ctx, t.config, host, nil, nil, "")
	if err != nil {
		return err
	}
	id := response.ID
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		if len(m.man.Databases) > 0 {
			if stopErr := stopBeforeOverwrite(cleanup, cli, id, m.service); stopErr != nil {
				err = errors.Join(err, stopErr)
			}
		}
		if removeErr := cli.ContainerRemove(cleanup, id, container.RemoveOptions{Force: true, RemoveVolumes: true}); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("remove temporary recovery container %s: %w", id, removeErr))
		}
	}()
	inspect, err := cli.ContainerInspect(ctx, id)
	if err != nil {
		return err
	}
	if !stageMountsMatch(t.mounts, inspect.Mounts) || len(dockercli.WithheldMounts(inspect.Mounts)) > 0 {
		return errors.New("image added unexpected mounts")
	}
	o := stackServiceRestoreOptions(m, m.man.NodeID, opts)
	o.TargetID = id
	o.stageOnly = true
	if len(m.man.Databases) > 0 {
		return e.restoreDatabaseFromDump(ctx, cli, m.backup, m.man, o)
	}
	return e.restoreFiles(ctx, cli, m.backup, m.man, o)
}

func stageOverlaps(a, b string) bool {
	return a == b || strings.HasPrefix(a, strings.TrimSuffix(b, "/")+"/") || strings.HasPrefix(b, strings.TrimSuffix(a, "/")+"/")
}

// Overlap with another container, a daemon socket or host runtime storage
// disqualifies the entire plan, even when Compose also declares other volumes.
func stageDirectory(v VolumeRef) bool {
	if v.Type != "bind" || v.Kind != dockercli.MountKindDir || path.Clean(v.Source) != v.Source || path.Dir(v.Source) == "/" || dockercli.ValidateFetchPath(v.Source) != nil || dockercli.ReachesDaemonSocket(v.Source) {
		return false
	}
	for _, root := range []string{"/dev", "/etc", "/sys", "/proc", "/run", "/var/run", "/var/lib/docker", "/var/lib/containerd", "/data/compose"} {
		if stageOverlaps(v.Source, root) {
			return false
		}
	}
	return true
}

// A never-started, read-only holder lets the ordinary verified backup path
// take a local rollback copy of an existing bind without running the app.
func (e *Engine) snapshotStageBind(ctx context.Context, cli *client.Client, m *stackService, v VolumeRef) (err error) {
	holder := &container.Config{Image: dockercli.SidecarImage(), Cmd: []string{"true"}, Labels: map[string]string{"dockback.restore.stage": m.backup.ID}}
	host := &container.HostConfig{NetworkMode: "none", Mounts: []mount.Mount{{Type: mount.TypeBind, Source: v.Source, Target: v.Destination, ReadOnly: true}}}
	created, err := cli.ContainerCreate(ctx, holder, host, nil, nil, "")
	if err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err = errors.Join(err, cli.ContainerRemove(cleanup, created.ID, container.RemoveOptions{RemoveVolumes: true}))
	}()
	node := m.man.NodeID
	if n, nerr := e.Store.GetNode(node); nerr == nil && n.Name != "" {
		node = n.Name
	}
	sid, err := e.Run(ctx, node, Options{NodeID: m.man.NodeID, ContainerID: created.ID, IncludeMounts: []string{v.Destination}, SelectionEphemeral: true, Compression: "balanced", ForceFull: true, SkipRetention: true, DestinationsExplicit: true, Label: "Before Portainer restore of " + m.man.TargetName + " " + v.Destination})
	if err != nil {
		return err
	}
	b, err := e.Store.GetBackup(sid)
	var manifest Manifest
	if err != nil || b.Verified != "verified" || json.Unmarshal([]byte(b.ManifestJSON), &manifest) != nil || len(manifest.Volumes) != 1 || manifest.Volumes[0].Source != v.Source || manifest.Volumes[0].Destination != v.Destination || manifest.HasUncoveredSkip() {
		return errors.New("host directory safety snapshot is incomplete")
	}
	e.logf("stack:"+m.man.Stack, "INFO", "Verified host directory safety snapshot %s for %s", sid, v.Destination)
	return nil
}

func stageMountsMatch(want []mount.Mount, actual []types.MountPoint) bool {
	if len(want) != len(actual) {
		return false
	}
	for _, v := range want {
		found := false
		for _, a := range actual {
			if a.Type != v.Type || a.Destination != v.Target {
				continue
			}
			found = (v.Type == mount.TypeVolume && a.Name == v.Source) || (v.Type == mount.TypeBind && a.Source == v.Source)
			break
		}
		if !found {
			return false
		}
	}
	return true
}
