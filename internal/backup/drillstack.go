package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/docker/docker/client"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// A container that needs other services cannot be judged alone: with no
// database to reach, an application that is perfectly restorable exits on boot
// and the drill used to call its backup unusable. So a drill of such a
// container boots the services it depends on beside it, each from its own
// backup, on a network only the drill's containers are on.

const (
	// How far back in a stack's history the backup of a needed service is
	// looked for.
	drillCompanionHistory = 500
	engineRedis           = "redis"
	backupStatusSuccess   = "success"
	companionDateLayout   = "2006-01-02 15:04"
)

// drillCompanion is the backup a needed service is booted from.
type drillCompanion struct {
	backup *store.Backup
	man    *Manifest
}

func serviceOf(man *Manifest) string {
	if man.Service != "" {
		return man.Service
	}
	return man.TargetName
}

// dependenciesOf is the services a container needs: what its own labels said,
// or without them what the stack's compose files declare for its service.
func dependenciesOf(man *Manifest) []string {
	if len(man.DependsOn) > 0 {
		return man.DependsOn
	}
	return man.ComposeDependsOn[serviceOf(man)]
}

// companionOf picks the backup a needed service is booted from: the one taken
// in the same consistent snapshot as the drilled backup, and otherwise the one
// taken closest to it in time, since an application is restored beside the
// data it ran with.
func companionOf(service string, drilled *store.Backup, snapshot string, history []drillCompanion) (drillCompanion, bool) {
	var closest drillCompanion
	found := false
	for _, candidate := range history {
		if serviceOf(candidate.man) != service || candidate.backup.ID == drilled.ID {
			continue
		}
		if snapshot != "" && candidate.man.ConsistencyGroup == snapshot {
			return candidate, true
		}
		if !found || apart(candidate.backup, drilled) < apart(closest.backup, drilled) {
			closest, found = candidate, true
		}
	}
	return closest, found
}

// apart is the seconds between two backups.
func apart(one, other *store.Backup) int64 {
	if one.CreatedAt < other.CreatedAt {
		return other.CreatedAt - one.CreatedAt
	}
	return one.CreatedAt - other.CreatedAt
}

// companionsFor returns the backups to boot beside a drilled one, in the order
// they have to start: every service it depends on, and theirs. missing names a
// needed service that has no backup among history, and then none is returned.
func companionsFor(drilled *store.Backup, man *Manifest, history []drillCompanion) (ordered []drillCompanion, missing string) {
	placed := map[string]bool{serviceOf(man): true}
	var place func(needed []string) string
	place = func(needed []string) string {
		for _, service := range needed {
			if placed[service] {
				continue
			}
			placed[service] = true
			companion, found := companionOf(service, drilled, man.ConsistencyGroup, history)
			if !found {
				return service
			}
			if missing := place(dependenciesOf(companion.man)); missing != "" {
				return missing
			}
			ordered = append(ordered, companion)
		}
		return ""
	}
	if missing := place(dependenciesOf(man)); missing != "" {
		return nil, missing
	}
	return ordered, ""
}

// drillCompanionsOf finds the backups to boot beside b. alone says why the
// container is booted by itself although it depends on other services.
func (e *Engine) drillCompanionsOf(b *store.Backup, man *Manifest) (companions []drillCompanion, alone string) {
	needed := dependenciesOf(man)
	if len(needed) == 0 || b.Stack == "" {
		return nil, ""
	}
	rows, err := e.Store.ListBackupsForStack(b.NodeID, b.Stack, drillCompanionHistory)
	if err != nil {
		return nil, fmt.Sprintf("it depends on %s, and the stack's backups could not be listed to boot them beside it: %v", strings.Join(needed, ", "), err)
	}
	companions, missing := companionsFor(b, man, e.bootableAmong(rows))
	if missing != "" {
		return nil, fmt.Sprintf("it was booted alone: it depends on %s, and %s has no backup this DockBack can open to boot beside it", strings.Join(needed, ", "), missing)
	}
	return companions, ""
}

// bootableAmong is the successful backups whose archive this instance can open.
func (e *Engine) bootableAmong(rows []*store.Backup) []drillCompanion {
	var bootable []drillCompanion
	for _, row := range rows {
		man := &Manifest{}
		if row.Status != backupStatusSuccess || unmarshal(row.ManifestJSON, man) != nil || e.sealedBeyondReach(man) {
			continue
		}
		bootable = append(bootable, drillCompanion{backup: row, man: man})
	}
	return bootable
}

// bootDrilledApp boots the drilled container from its backup: beside the
// services it depends on when their backups and a closed network can be had,
// and alone otherwise.
func (e *Engine) bootDrilledApp(ctx context.Context, cli *client.Client, b *store.Backup, man *Manifest, material *drillMaterial) (string, []string, error) {
	companions, alone := e.drillCompanionsOf(b, man)
	if len(companions) == 0 {
		return bootAlone(ctx, cli, man, material, alone)
	}
	drillNetwork, err := dockercli.CreateDrillNetwork(ctx, cli)
	if err != nil {
		return bootAlone(ctx, cli, man, material, "it was booted alone, without the services it depends on: "+err.Error())
	}
	// Registered first, so it runs after every container on it is gone.
	defer drillNetwork.Remove()
	return e.bootBesideCompanions(ctx, cli, drillNetwork, man, material, companions)
}

// bootAlone boots the container with no network at all. alone, when set, says
// why a container that depends on other services was booted without them, and
// goes with a failure: it is the likeliest reason for one.
func bootAlone(ctx context.Context, cli *client.Client, man *Manifest, material *drillMaterial, alone string) (string, []string, error) {
	started, err := startDrillContainer(ctx, cli, man, material, nil, nil)
	if err != nil {
		return "", nil, err
	}
	defer started.Remove()
	summary, err := dockercli.WaitDrillBoot(ctx, cli, started.ID)
	if err != nil && alone != "" {
		err = fmt.Errorf("%w — %s", err, alone)
	}
	return summary, started.Env, err
}

func (e *Engine) bootBesideCompanions(ctx context.Context, cli *client.Client, drillNetwork *dockercli.DrillNetwork, man *Manifest, material *drillMaterial, companions []drillCompanion) (string, []string, error) {
	var beside []string
	for _, companion := range companions {
		started, err := e.startCompanion(ctx, cli, drillNetwork, companion)
		if err != nil {
			return "", nil, fmt.Errorf("%s, which this container depends on, could not be booted beside it from its backup of %s: %w",
				serviceOf(companion.man), time.Unix(companion.backup.CreatedAt, 0).UTC().Format(companionDateLayout), err)
		}
		defer started.Remove()
		beside = append(beside, serviceOf(companion.man))
	}

	started, err := startDrillContainer(ctx, cli, man, material, drillNetwork.Seat(drillAliases(man, material.inspect)), nil)
	if err != nil {
		return "", nil, err
	}
	defer started.Remove()
	summary, err := dockercli.WaitDrillBoot(ctx, cli, started.ID)
	if err != nil {
		return "", nil, err
	}
	return summary + ", beside " + strings.Join(beside, ", ") + " booted from their own backups", started.Env, nil
}

// startCompanion boots one needed service from its backup and waits until the
// container that needs it can be started: its dumps imported, and the service
// healthy or settled.
func (e *Engine) startCompanion(ctx context.Context, cli *client.Client, drillNetwork *dockercli.DrillNetwork, companion drillCompanion) (*dockercli.DrillContainer, error) {
	material, failure := e.readDrillMaterial(ctx, companion.backup, companion.man)
	if failure != "" {
		return nil, errors.New(failure)
	}
	defer material.discard()
	started, err := startDrillContainer(ctx, cli, companion.man, material, drillNetwork.Seat(drillAliases(companion.man, material.inspect)), dumpedDataDirs(companion.man, material))
	if err != nil {
		return nil, err
	}
	if err := e.importCompanionDumps(ctx, cli, started.ID, companion, material); err != nil {
		started.Remove()
		return nil, err
	}
	if err := dockercli.WaitDrillCompanion(ctx, cli, started.ID); err != nil {
		started.Remove()
		return nil, err
	}
	return started, nil
}

// importCompanionDumps imports a needed service's database dumps the way a
// restore does, with the credentials its recorded environment sets up.
//
// ponytail: a Redis snapshot is not loaded, so a needed Redis boots empty. It
// is nearly always a cache; load the snapshot before the start if an
// application turns out to refuse an empty one.
func (e *Engine) importCompanionDumps(ctx context.Context, cli *client.Client, containerID string, companion drillCompanion, material *drillMaterial) error {
	for _, dump := range material.dumps {
		if dump.engine == engineRedis {
			continue
		}
		if err := dockercli.WaitForDB(ctx, cli, containerID, dump.engine); err != nil {
			return fmt.Errorf("its %s did not come up: %w", dump.engine, err)
		}
		if err := e.importCompanionDump(ctx, cli, containerID, companion, dump); err != nil {
			return fmt.Errorf("its %s dump did not import: %w", dump.engine, err)
		}
	}
	return nil
}

func (e *Engine) importCompanionDump(ctx context.Context, cli *client.Client, containerID string, companion drillCompanion, dump drillDump) error {
	spooled, err := os.Open(dump.tmp)
	if err != nil {
		return err
	}
	defer spooled.Close()
	return e.importDatabase(ctx, cli, companion.backup.ID, containerID, dump.engine, spooled, dbDumpForEntry(companion.man, dump.member), embeddedDumpFor(companion.man))
}

// startDrillContainer restores one backup's data into a throwaway container
// and starts it, on the drill's network when it has a seat there.
func startDrillContainer(ctx context.Context, cli *client.Client, man *Manifest, material *drillMaterial, seat *dockercli.DrillSeat, emptyBeforeStart []string) (*dockercli.DrillContainer, error) {
	payload, closePayload, err := openDrillPayload(material.volumes)
	if err != nil {
		return nil, fmt.Errorf("reopening volume payload: %w", err)
	}
	defer closePayload()
	return dockercli.StartDrillApp(ctx, cli, dockercli.DrillApp{
		Image: drillImageRef(man), InspectJSON: material.inspect, Directories: material.plan.directories,
		Payload: payload, Files: material.files, Seat: seat,
		EmptyBeforeStart: emptyBeforeStart,
	})
}

// dumpedDataDirs is the database data directories a companion's payload may
// have filled with raw files although a dump of the same database is imported
// after the start. An application that runs its own bundled server imports
// over what it made, so nothing of its is emptied.
func dumpedDataDirs(man *Manifest, material *drillMaterial) []string {
	if material.volumes == "" || embeddedDumpFor(man) != nil {
		return nil
	}
	env := dockercli.ContainerEnv(material.inspect)
	var folders []string
	for _, dump := range man.Databases {
		folder := dump.DataDir
		if folder == "" {
			folder = dockercli.DatabaseDataDir(dump.Engine, env)
		}
		if dump.Engine != engineRedis && liesInAnyOf(folder, material.plan.directories) && !slices.Contains(folders, folder) {
			folders = append(folders, folder)
		}
	}
	return folders
}

// liesInAnyOf reports whether a folder is one of the directories or below one.
func liesInAnyOf(folder string, directories []string) bool {
	if folder == "" {
		return false
	}
	cleaned := path.Clean(folder)
	for _, directory := range directories {
		root := path.Clean(directory)
		if cleaned == root || strings.HasPrefix(cleaned, strings.TrimSuffix(root, "/")+"/") {
			return true
		}
	}
	return false
}

// drillAliases is the names the other containers of the drill look this one up
// by: its compose service, its container name, and every name it answered to
// on its recorded networks.
func drillAliases(man *Manifest, inspect []byte) []string {
	var aliases []string
	for _, name := range append([]string{man.Service, man.TargetName}, dockercli.RecordedNetworkNames(inspect)...) {
		if name != "" && !slices.Contains(aliases, name) {
			aliases = append(aliases, name)
		}
	}
	return aliases
}
