package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
	"go.yaml.in/yaml/v3"

	"dockback/internal/dockercli"
)

// A layer disappears on down. An image-declared anonymous volume survives
// down but Compose attaches a different volume on the next up. Only promote
// those two cases. In particular never shadow a bind, a user-selected volume,
// a nested mount or an explicit read-only /data.
var anonymousRedisVolume = regexp.MustCompile("^[0-9a-f]{64}$")

func redisNeedsVolume(insp types.ContainerJSON, dir string) (old string, promote bool) {
	if insp.ContainerJSONBase == nil || insp.HostConfig == nil || insp.Config == nil {
		return "", false
	}
	h := insp.HostConfig
	if h.ReadonlyRootfs || len(h.VolumesFrom) != 0 || h.VolumeDriver != "" && h.VolumeDriver != "local" {
		return "", false
	}
	overlaps := func(p string) bool {
		p = path.Clean(p)
		return holdsPath(p, dir) || holdsPath(dir, p)
	}
	for _, m := range h.Mounts {
		if overlaps(m.Target) {
			return "", false
		}
	}
	for _, b := range h.Binds {
		parts := strings.Split(b, ":")
		if len(parts) < 2 || overlaps(parts[1]) {
			return "", false
		}
	}
	for p := range h.Tmpfs {
		if overlaps(p) {
			return "", false
		}
	}
	for _, m := range insp.Mounts {
		if !overlaps(m.Destination) {
			continue
		}
		if m.Type != mount.TypeVolume || m.Destination != dir || !m.RW || m.Driver != "local" ||
			!anonymousRedisVolume.MatchString(m.Name) {
			return "", false
		}
		if _, imageVolume := insp.Config.Volumes[dir]; !imageVolume {
			return "", false
		}
		old = m.Name
	}
	return old, true
}

// Give the recreated broker a fresh, explicitly named volume before loading
// its snapshot. Docker populates it with the image's directory permissions.
// The original inspect and manifest remain the record of the source.
func prepareRedisVolume(raw []byte, man *Manifest, opts RestoreOptions) ([]byte, string, error) {
	if opts.redisVolume == nil || man == nil || !opts.Database || !opts.ReconstructHost || opts.FilesOnly ||
		opts.rollback || opts.AsName != "" || len(man.Databases) == 0 || man.Databases[0].Engine != "redis" ||
		embeddedDumpFor(man) != nil {
		return raw, "", nil
	}
	var insp types.ContainerJSON
	if err := json.Unmarshal(raw, &insp); err != nil {
		return nil, "", err
	}
	dir := dockercli.DBDataDir("redis")
	old, promote := redisNeedsVolume(insp, dir)
	if !promote {
		return raw, "", nil
	}
	name := "dockback-redis-" + newID()
	insp.HostConfig.Mounts = append(insp.HostConfig.Mounts, mount.Mount{
		Type: mount.TypeVolume, Source: name, Target: dir,
	})
	updated, err := json.Marshal(insp)
	if err != nil {
		return nil, "", err
	}
	*opts.redisVolume = name
	return updated, old, nil
}

const redisOverrideName = "compose.override.yaml"

// Keep the original file byte-for-byte. An external volume must already
// exist, so Compose cannot silently start a new, empty broker if it is lost.
func redisOverride(services map[string]string) ([]byte, error) {
	mounts, volumes := map[string]any{}, map[string]any{}
	for service, name := range services {
		mounts[service] = map[string]any{"volumes": []string{name + ":" + dockercli.DBDataDir("redis")}}
		volumes[name] = map[string]any{"external": true}
	}
	body, err := yaml.Marshal(map[string]any{"services": mounts, "volumes": volumes})
	if err != nil {
		return nil, err
	}
	return append([]byte("# DockBack: keep restored Redis/Valkey data attached across compose down and up.\n"), body...), nil
}

// Publish only after replaying the archived folder. An existing override
// in any of Compose's default locations must never be replaced or masked.
func (e *Engine) restoreRedisOverride(ctx context.Context, cli *client.Client, res *dockercli.HostReconstructResult,
	layout *stackFolderLayout, order []*stackService, ordered bool, env []byte, logID string) error {
	services := map[string]string{}
	for _, s := range order {
		if s != nil && s.redisVolume != "" {
			services[s.service] = s.redisVolume
			e.logf(logID, "INFO", "Restored %s uses volume %s at /data. Keep this volume when redeploying.", s.service, s.redisVolume)
		}
	}
	if len(services) == 0 || !layout.PrimaryOriginal {
		return nil // a generated primary already references the live named mounts
	}
	if ordered || !dockercli.IsDefaultComposeName(path.Base(res.Path)) || slices.Contains(envKeys(env), "COMPOSE_FILE") {
		return errors.New("the project uses explicit Compose inputs. Add the logged Redis volume mappings to those inputs before redeploying")
	}
	// If the captured file has drifted, never synthesize an extra service
	// (or override another service's storage) on a name alone.
	var primary struct {
		Services map[string]struct {
			Volumes []any
		}
	}
	if err := yaml.Unmarshal(layout.Primary, &primary); err != nil {
		return fmt.Errorf("cannot check the original Compose services for Redis storage: %w", err)
	}
	for service := range services {
		svc, found := primary.Services[service]
		if !found || declaresRedisStorage(svc.Volumes) {
			return fmt.Errorf("cannot safely add storage for %s to the original Compose inputs. Check the logged Redis volume before redeploying", service)
		}
	}
	var paths []string
	for _, name := range []string{"compose.override.yml", "docker-compose.override.yaml", "docker-compose.override.yml"} {
		paths = append(paths, path.Join(res.Dir, name))
	}
	kinds, err := dockercli.ProbeHostPaths(ctx, cli, paths)
	if err != nil {
		return fmt.Errorf("checking for existing Compose overrides: %w", err)
	}
	for _, p := range paths {
		if kinds[p] != dockercli.HostPathMissing {
			return fmt.Errorf("cannot safely add %s alongside %s. Preserve the existing file and add the logged Redis volume mappings before redeploying", redisOverrideName, p)
		}
	}
	body, err := redisOverride(services)
	if err != nil {
		return err
	}
	if err := publishProjectInputs(ctx, cli, res.Dir, res.Owner, []dockercli.NamedFile{{Name: redisOverrideName, Content: body}}); err != nil {
		return fmt.Errorf("add the logged Redis volume mappings before redeploying: %w", err)
	}
	layout.Override = redisOverrideName
	e.logf(logID, "INFO", "Keep %s alongside the original Compose file. It reconnects Redis/Valkey storage after docker compose down. If using -f, include -f %s last.", redisOverrideName, redisOverrideName)
	return nil
}

// Both short and long forms may carry a mount that was added to the
// operator's Compose file after the running container was created.
func declaresRedisStorage(volumes []any) bool {
	dir := dockercli.DBDataDir("redis")
	for _, value := range volumes {
		var target string
		switch v := value.(type) {
		case string:
			parts := strings.Split(v, ":")
			target = parts[0]
			if len(parts) > 1 {
				target = parts[1]
			}
		case map[string]any:
			target, _ = v["target"].(string)
		}
		if !path.IsAbs(target) || holdsPath(path.Clean(target), dir) || holdsPath(dir, path.Clean(target)) {
			return true
		}
	}
	return false
}
