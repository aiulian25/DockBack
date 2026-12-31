package dockercli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
)

// What one drill's throwaway container may use. A drill shares the node with the
// workloads it protects, so it is held to a budget: generous enough for a database
// import or an application's first start, small enough that it cannot starve the
// host. A drill that needs more fails visibly rather than taking it.
const (
	drillMemoryBytes = 2 << 30
	drillNanoCPUs    = 2_000_000_000
	drillPidsLimit   = 1024
)

func drillResources() container.Resources {
	pids := int64(drillPidsLimit)
	return container.Resources{Memory: drillMemoryBytes, NanoCPUs: drillNanoCPUs, PidsLimit: &pids}
}

// VerifyRestoreDB test-restores a database dump into a THROWAWAY, fully isolated
// container and runs a sanity query — proving the dump actually re-imports and
// returns data, not just that it decompresses (PLAN §4.3). The container is
// network-isolated (`none`), publishes no ports, mounts no host data, uses
// ephemeral credentials, and is force-removed (with its anonymous volume) on
// exit, so it can never touch the real container or its data. Returns a short
// human summary (e.g. "12 tables").
func VerifyRestoreDB(ctx context.Context, c *client.Client, image, engine string, dump io.Reader) (string, error) {
	// Redis snapshots are a binary RDB loaded at boot, not a stream importable
	// into a throwaway server over a socket. Validate the RDB magic header (every
	// valid RDB begins with the ASCII bytes "REDIS") as the integrity proof — the
	// same "archive intact" guarantee file-volume backups get, without spinning a
	// container. The rest of the stream is drained so the caller's reader is fully
	// consumed.
	if engine == "redis" {
		head := make([]byte, 5)
		n, _ := io.ReadFull(dump, head)
		_, _ = io.Copy(io.Discard, dump)
		if n < 5 || string(head[:n]) != "REDIS" {
			return "", fmt.Errorf("not a valid Redis RDB snapshot (missing REDIS magic header)")
		}
		return "RDB snapshot header OK", nil
	}
	if image == "" {
		return "", fmt.Errorf("no image recorded for the database — cannot test-restore")
	}
	drillImage, err := EnsureDrillImage(ctx, c, image)
	if err != nil {
		return "", fmt.Errorf("pull %s: %w", image, err)
	}
	// #36: registered BEFORE the container's own removal, so LIFO runs it after —
	// an image is never removable while the container built on it still exists.
	var drillContainerID string
	defer func() { ReleaseDrillImage(ctx, c, drillImage, drillContainerID) }()

	name, drillOver := nameDrillUnderWay()
	defer drillOver()
	created, err := c.ContainerCreate(ctx,
		&container.Config{Image: image, Env: dbInitEnv(engine, randPassword()), Labels: sidecarLabels()},
		&container.HostConfig{NetworkMode: "none", AutoRemove: false, Resources: drillResources()},
		nil, nil, name)
	if err != nil {
		return "", fmt.Errorf("create throwaway db: %w", err)
	}
	id := created.ID
	drillContainerID = id
	defer endDrillContainer(c, id, name, drillOver)

	if err := c.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
		return "", fmt.Errorf("start throwaway db: %w", err)
	}
	if err := WaitForDB(ctx, c, id, engine); err != nil {
		return "", fmt.Errorf("throwaway db not ready: %w", err)
	}
	if err := ExecStdin(ctx, c, id, dbImportCommand(engine), dump); err != nil {
		return "", fmt.Errorf("re-import failed: %w", err)
	}
	out, err := ExecCapture(ctx, c, id, dbSanityQuery(engine))
	if err != nil {
		return "", fmt.Errorf("sanity query failed: %w", err)
	}
	return dbSanitySummary(engine, out), nil
}

// defaultDrillBootWait bounds how long the volume drill waits for the throwaway app
// to come up before judging it. Kept short by default: many apps need external
// dependencies (a database, another service) that aren't present in isolation, so
// "started and stayed up" is the realistic bar — a full healthy state is a bonus,
// not required. Configurable so a slow image isn't failed on a drill (F30).
const defaultDrillBootWait = 45 * time.Second

// drillBootWaitOverride is a runtime override (seconds) set from the in-app
// setting (F30). <=0 = use the default. Mirrors dbReadyTimeoutOverride.
var drillBootWaitOverride atomic.Int64

// SetDrillBootWait sets (or clears, with <=0) the drill boot-wait override (seconds).
func SetDrillBootWait(seconds int) {
	if seconds < 0 {
		seconds = 0
	}
	drillBootWaitOverride.Store(int64(seconds))
}

// drillBootWait returns the effective drill boot-wait: the runtime override when
// set, else the default (45s).
func drillBootWait() time.Duration {
	if n := drillBootWaitOverride.Load(); n > 0 {
		return time.Duration(n) * time.Second
	}
	return defaultDrillBootWait
}

// DrillBootWaitSeconds returns the effective drill boot-wait in seconds, so the API
// can show the value a drill will actually use (F30).
func DrillBootWaitSeconds() int { return int(drillBootWait() / time.Second) }

// DrillApp is what a drill boots one throwaway container from. Directories are
// the mount destinations to (re)create as throwaway volumes: the directories
// the volume payload fills. Payload is nil when the backup holds none. Files
// are the mounts whose root is a single file, written into the throwaway's own
// filesystem. Seat is nil for a container that boots alone, with no network.
// EmptyBeforeStart are folders emptied once the payload is in place: the data
// directory of a database whose dump is imported after the start, which the
// engine must find empty to initialise.
type DrillApp struct {
	Image            string
	InspectJSON      []byte
	Directories      []string
	Payload          io.Reader
	Files            []DrillFile
	Seat             *DrillSeat
	EmptyBeforeStart []string
}

// DrillContainer is a throwaway container a drill has started. Env is the
// environment it ACTUALLY booted with, read back from the daemon rather than
// assumed from what was asked for (#38): when the recorded inspect does not
// parse, the drill boots with no environment at all and looks exactly as
// healthy.
type DrillContainer struct {
	ID     string
	Env    []string
	remove func()
}

// Remove force-removes the container and its anonymous volumes, and then the
// image a drill pulled for it when nothing else uses that image.
func (started *DrillContainer) Remove() { started.remove() }

// StartDrillApp test-restores a volume/app backup into a THROWAWAY container,
// to prove the app actually reconstitutes from its captured volume data, not
// just that the archive decompresses (F5). It extracts the volume payload into
// FRESH anonymous volumes at the recorded mount destinations (never the real
// named volumes or host binds) and boots the recorded image with the backup's
// own Config (env/cmd/entrypoint/healthcheck, so it starts realistically) but a
// LOCKED-DOWN HostConfig: no network, or only the drill's own closed one, no
// host mounts, no inherited privileges/capabilities/devices, no restart loop,
// no published ports. The caller judges the boot (WaitDrillBoot) and removes
// the container, which takes its anonymous volumes with it.
func StartDrillApp(ctx context.Context, c *client.Client, app DrillApp) (*DrillContainer, error) {
	if app.Image == "" {
		return nil, fmt.Errorf("no image recorded for this backup — cannot boot a test-restore")
	}
	drillImage, err := EnsureDrillImage(ctx, c, app.Image)
	if err != nil {
		return nil, fmt.Errorf("pull %s: %w", app.Image, err)
	}

	// Start from just the image + our sidecar marker, then layer on ONLY the safe
	// parts of the recorded config so the app boots the way it really does. The
	// HostConfig is built fresh and locked down — we never reuse the original's
	// binds, privileges, capabilities, devices, or restart policy.
	cfg := &container.Config{Image: app.Image, Labels: sidecarLabels()}
	if len(app.InspectJSON) > 0 {
		var insp types.ContainerJSON
		if json.Unmarshal(app.InspectJSON, &insp) == nil && insp.Config != nil {
			cfg.Env = insp.Config.Env
			cfg.Cmd = insp.Config.Cmd
			cfg.Entrypoint = insp.Config.Entrypoint
			cfg.WorkingDir = insp.Config.WorkingDir
			cfg.User = insp.Config.User
			cfg.Healthcheck = insp.Config.Healthcheck
			cfg.Labels = drillLabels(insp.Config.Labels)
		}
	}
	// Fresh ANONYMOUS volumes at each recorded destination — Docker materializes
	// them on create; the tar payload is extracted into them below. This is what
	// keeps the drill off the real named volumes and host bind paths.
	if len(app.Directories) > 0 {
		cfg.Volumes = make(map[string]struct{}, len(app.Directories))
		for _, d := range app.Directories {
			if d != "" {
				cfg.Volumes[d] = struct{}{}
			}
		}
	}

	name, drillOver := nameDrillUnderWay()
	hostCfg := &container.HostConfig{
		NetworkMode:   app.Seat.networkMode(), // no network, or only the drill's own
		AutoRemove:    false,
		RestartPolicy: container.RestartPolicy{Name: "no"}, // no crash-loop; a clean exit signal
		// Binds / Mounts deliberately empty — no host data, ever.
		Resources: drillResources(),
	}
	created, err := c.ContainerCreate(ctx, cfg, hostCfg, app.Seat.endpoints(), nil, name)
	if err != nil {
		drillOver()
		ReleaseDrillImage(ctx, c, drillImage, "")
		return nil, fmt.Errorf("create throwaway app: %w", err)
	}
	id := created.ID
	// #36: the image goes after the container: an image is never removable
	// while the container built on it still exists.
	started := &DrillContainer{ID: id, Env: cfg.Env, remove: func() {
		endDrillContainer(c, id, name, drillOver)
		drillOver()
		ReleaseDrillImage(ctx, c, drillImage, id)
	}}

	// Extract the captured volume payload into the throwaway's fresh volumes via the
	// same --volumes-from tar path a real restore uses. A corrupt/short payload
	// fails here.
	if app.Payload != nil {
		if err := UntarToVolumes(ctx, c, id, app.Payload); err != nil {
			started.Remove()
			return nil, fmt.Errorf("volume data failed to extract into a fresh volume: %w", err)
		}
	}
	if err := stageDrillFiles(ctx, c, id, app.Files); err != nil {
		started.Remove()
		return nil, err
	}
	for _, folder := range app.EmptyBeforeStart {
		if err := WipeDir(ctx, c, id, folder); err != nil {
			started.Remove()
			return nil, err
		}
	}
	if err := c.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
		started.Remove()
		return nil, fmt.Errorf("throwaway app did not start: %w", err)
	}
	if insp, ierr := c.ContainerInspect(ctx, id); ierr == nil && insp.Config != nil {
		started.Env = insp.Config.Env
	}
	return started, nil
}

// DrillFile is one mount of the backup whose root is a single file. A drill
// mounts nothing of the host, so the file is written into the throwaway
// container's own filesystem at the path the application reads it from.
type DrillFile struct {
	Destination string
	Content     []byte
	Mode        int64
	UID, GID    int
}

const containerRoot = "/"

// stageDrillFiles writes each file into the created, not yet started container.
// Each travels as one regular-file entry named by its whole path and unpacked
// at the root, so the daemon makes any folder above it that the image lacks
// and the entry cannot change a folder the image has.
func stageDrillFiles(ctx context.Context, c *client.Client, id string, files []DrillFile) error {
	for _, file := range files {
		folder, name, err := splitContainerPath(file.Destination)
		if err != nil {
			return fmt.Errorf("the file mounted at %q cannot be staged: %w", file.Destination, err)
		}
		member := strings.TrimPrefix(path.Join(folder, name), containerRoot)
		meta := FileMeta{Mode: file.Mode, Size: int64(len(file.Content)), UID: file.UID, GID: file.GID}
		staged := singleFileTar(member, meta, bytes.NewReader(file.Content))
		err = c.CopyToContainer(ctx, id, containerRoot, staged, container.CopyToContainerOptions{})
		staged.Close()
		if err != nil {
			return fmt.Errorf("the file mounted at %s could not be staged in the throwaway container: %w", file.Destination, err)
		}
	}
	return nil
}

// drillLabels is what a drill's throwaway container carries: the recorded
// container's labels, without the ones that make it somebody (claimsIdentity),
// and always the sidecar marker, so leftover sweeps still recognize it as an
// ephemeral DockBack container.
//
// With the compose labels the throwaway was listed as one more member of the
// live stack for as long as it ran, and a stack backup begun then took it. With
// the dockback.* labels it was given the owner's backup policy under its own
// name.
func drillLabels(recorded map[string]string) map[string]string {
	labels := make(map[string]string, len(recorded)+1)
	for key, value := range recorded {
		if !claimsIdentity(key) {
			labels[key] = value
		}
	}
	for key, value := range sidecarLabels() {
		labels[key] = value
	}
	return labels
}

// A drill's throwaway container is named with the prefix, and then this many
// random bytes in lowercase hex.
const (
	drillNamePrefix      = "dockback-drill-"
	drillNameRandomBytes = 6
	lowercaseHexDigits   = "0123456789abcdef"
)

// IsDrillContainerName reports whether a container name is one a drill gave its
// throwaway container. The name is random and is not given twice, so whatever
// the catalog holds under one was not put there for a workload of the
// operator's.
func IsDrillContainerName(name string) bool {
	random, hasPrefix := strings.CutPrefix(name, drillNamePrefix)
	if !hasPrefix || len(random) != hex.EncodedLen(drillNameRandomBytes) {
		return false
	}
	return strings.Trim(random, lowercaseHexDigits) == ""
}

// drillsUnderWay holds the names of the throwaway containers that the drills of
// this process are using, so the sweep of leftovers (RemoveOrphanSidecars) can
// tell them from one that a process that is gone left behind.
var drillsUnderWay sync.Map

// nameDrillUnderWay names a drill's throwaway container, and holds the name as
// under way until over is called. The name is held before the container exists,
// so no sweep can come between its creation and its being known.
func nameDrillUnderWay() (name string, over func()) {
	name = drillNamePrefix + randHex(drillNameRandomBytes)
	drillsUnderWay.Store(name, struct{}{})
	return name, func() { drillsUnderWay.Delete(name) }
}

func drillIsUnderWay(name string) bool {
	_, underWay := drillsUnderWay.Load(name)
	return underWay
}

const drillRemovalTimeout = 60 * time.Second

// removeDrillContainer force-removes a drill's throwaway container, and the
// anonymous volumes its copy of the data was restored into.
func removeDrillContainer(c *client.Client, id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), drillRemovalTimeout)
	defer cancel()
	return c.ContainerRemove(ctx, id, container.RemoveOptions{Force: true, RemoveVolumes: true})
}

// drillsLeftBehind holds the names of the throwaway containers that a drill of
// this process could not remove, each until a refresh of its node has seen it
// (TakeDrillsLeftBehindAmong).
var drillsLeftBehind sync.Map

// endDrillContainer removes a drill's throwaway container once the drill is
// done with it. One that could not be removed is a leftover from then on, and
// its name is kept so that its node is swept for it.
//
// The drill is over before the name is kept, and not only when the drill
// returns: a sweep that the kept name starts must not find the container still
// under way and pass over it.
func endDrillContainer(c *client.Client, id, name string, drillOver func()) {
	if removeDrillContainer(c, id) == nil {
		return
	}
	drillOver()
	drillsLeftBehind.Store(name, struct{}{})
}

// TakeDrillsLeftBehindAmong reports whether any of the listed containers is one
// that a drill of this process could not remove, and forgets each one it
// finds: the caller sweeps the node once for it.
func TakeDrillsLeftBehindAmong(listed []*Container) bool {
	found := false
	for _, listedContainer := range listed {
		if _, leftBehind := drillsLeftBehind.LoadAndDelete(listedContainer.Name); leftBehind {
			found = true
		}
	}
	return found
}

// WaitDrillBoot polls a throwaway app until a terminal verdict (see bootVerdict)
// or the boot deadline.
func WaitDrillBoot(ctx context.Context, c *client.Client, id string) (string, error) {
	return waitBootProof(ctx, c, id, func(string, time.Duration) bool { return false })
}

// waitBootProof ends the wait early, with the verdict of a deadline, once
// longEnough says so for the health status and the time waited so far.
func waitBootProof(ctx context.Context, c *client.Client, id string, longEnough func(healthStatus string, waited time.Duration) bool) (string, error) {
	began := time.Now()
	deadline := began.Add(drillBootWait())
	for {
		atDeadline := time.Now().After(deadline)
		insp, err := c.ContainerInspect(ctx, id)
		if err == nil && insp.State != nil {
			st := insp.State
			hs := ""
			if st.Health != nil {
				hs = st.Health.Status
			}
			judgedNow := atDeadline || longEnough(hs, time.Since(began))
			if summary, done, verr := bootVerdict(hs, st.Running, st.Restarting, st.ExitCode, judgedNow); done {
				// F91: a failed drill used to report only "container exited on boot
				// (code 1)", which says nothing about WHY. The app's own last words
				// usually do — and a drill result is recorded and alerted, so the
				// excerpt is redacted before it can leave the machine.
				if verr != nil {
					if tail, terr := ContainerLogTail(ctx, c, id, 20); terr == nil && strings.TrimSpace(tail) != "" {
						verr = fmt.Errorf("%w — last output: %s", verr, RedactLogSecrets(LastLines(tail, 8)))
					}
				}
				return summary, verr
			}
		} else if atDeadline {
			return "", fmt.Errorf("could not inspect throwaway container: %v", err)
		}
		time.Sleep(2 * time.Second)
	}
}

// bootVerdict judges a throwaway app's state during a volume drill. done=true
// means the verdict is final (summary or err); done=false means keep polling.
// Healthy is the strongest proof; still running at the deadline is a pass (its
// dependencies may simply be unavailable in isolation); an early NON-ZERO exit is
// a real failure — the restored data made the app crash. Pure, so it's
// unit-testable without Docker.
func bootVerdict(healthStatus string, running, restarting bool, exitCode int, atDeadline bool) (summary string, done bool, err error) {
	if healthStatus == "healthy" {
		return "app booted healthy in isolation", true, nil
	}
	if !running && !restarting {
		if exitCode == 0 {
			return "app booted and exited cleanly in isolation", true, nil
		}
		return "", true, fmt.Errorf("container exited on boot (code %d) — restored data may be unusable", exitCode)
	}
	if atDeadline {
		if running {
			if healthStatus != "" {
				return "app booted and is running in isolation (healthcheck needs its dependencies)", true, nil
			}
			return "app booted and stayed running in isolation", true, nil
		}
		return "", true, fmt.Errorf("container did not come up in isolation")
	}
	return "", false, nil // keep polling
}

// randHex returns n random bytes hex-encoded, for a unique throwaway name. A
// crypto/rand failure is fatal (impossible on Linux) rather than a guessable name.
func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// randPassword returns an ephemeral password for the throwaway verify container.
// A crypto/rand failure is fatal (never seed a guessable DB password), so panic
// rather than emit a weak one — impossible on Linux, belt-and-suspenders (SEC-9).
func randPassword() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// dbInitEnv is the environment a throwaway DB container needs to initialize so a
// dump can be imported over loopback. Isolation (network "none") makes trust
// auth safe for postgres.
func dbInitEnv(engine, pw string) []string {
	switch engine {
	case "mysql":
		return []string{"MYSQL_ROOT_PASSWORD=" + pw, "MARIADB_ROOT_PASSWORD=" + pw}
	case "postgres":
		return []string{"POSTGRES_PASSWORD=" + pw, "POSTGRES_HOST_AUTH_METHOD=trust"}
	default: // mongodb: no auth by default
		return nil
	}
}

// dbImportCommand pipes a dump (stdin) into the engine over loopback.
func dbImportCommand(engine string) []string {
	switch engine {
	case "postgres":
		return []string{"/bin/sh", "-c", `psql -h 127.0.0.1 -U "${POSTGRES_USER:-postgres}" -d postgres`}
	case "mysql":
		// Import as root through whichever method the image actually accepts, tried
		// in order (matches WaitForDB): TCP+password (official), TCP no-password
		// (linuxserver/mariadb, which ignores the root password), socket+password,
		// then socket via unix_socket. Each candidate is probed with SELECT 1 (which
		// doesn't read stdin) before exec'ing the client that streams the dump. The
		// password is passed via MYSQL_PWD, never on the argv.
		return []string{"/bin/sh", "-c", `CLI=mysql; command -v mariadb >/dev/null 2>&1 && CLI=mariadb; ` +
			`RP="${MYSQL_ROOT_PASSWORD:-$MARIADB_ROOT_PASSWORD}"; ` +
			`if MYSQL_PWD="$RP" "$CLI" -h127.0.0.1 -P3306 -uroot -e 'SELECT 1' >/dev/null 2>&1; then exec env MYSQL_PWD="$RP" "$CLI" --force -h127.0.0.1 -P3306 -uroot; fi; ` +
			`if "$CLI" -h127.0.0.1 -P3306 -uroot -e 'SELECT 1' >/dev/null 2>&1; then exec "$CLI" --force -h127.0.0.1 -P3306 -uroot; fi; ` +
			`if MYSQL_PWD="$RP" "$CLI" -uroot -e 'SELECT 1' >/dev/null 2>&1; then exec env MYSQL_PWD="$RP" "$CLI" --force -uroot; fi; ` +
			`exec "$CLI" --force -uroot`}
	case "mongodb":
		return []string{"/bin/sh", "-c", "mongorestore --host 127.0.0.1 --archive --drop"}
	}
	return []string{"/bin/sh", "-c", "cat >/dev/null"}
}

// dbSanityQuery returns a query that proves the imported data is usable.
func dbSanityQuery(engine string) []string {
	switch engine {
	case "postgres":
		// F120: count across EVERY connectable database, not just `postgres`.
		//
		// information_schema in PostgreSQL is per-database — it lists only the
		// tables of the database you are connected to. A pg_dumpall restores each
		// application into its OWN database (commafeed, wikijs, immich, …), so
		// connecting to `postgres` and counting there found nothing and every
		// Postgres backup reported a confident, permanent "0 tables".
		//
		// That is also exactly why MySQL was unaffected and reported real numbers:
		// its information_schema is server-wide. The asymmetry was the tell.
		//
		// pgConstraintCountCmd already walked the database list correctly; this is
		// the same walk, so the two cannot disagree about what exists.
		return []string{"/bin/sh", "-c", `U="${POSTGRES_USER:-postgres}"; ` +
			`T=0; D=0; ` +
			`for db in $(psql -h 127.0.0.1 -tAqX -U "$U" -d postgres -c "SELECT datname FROM pg_database WHERE datallowconn AND datname NOT IN ('template0','template1')" 2>/dev/null); do ` +
			`n=$(psql -h 127.0.0.1 -tAqX -U "$U" -d "$db" -c "SELECT count(*) FROM information_schema.tables WHERE table_schema NOT IN ('pg_catalog','information_schema')" 2>/dev/null); ` +
			// Only databases that actually HOLD tables are counted, so the empty
			// `postgres` maintenance database doesn't inflate the figure into
			// "13 tables in 2 databases" when there is plainly one.
			`[ -n "$n" ] || n=0; T=$((T+n)); [ "$n" -gt 0 ] && D=$((D+1)); done; ` +
			`printf 'tables=%s\ndatabases=%s\n' "$T" "$D"`}
	case "mysql":
		return []string{"/bin/sh", "-c", `CLI=mysql; command -v mariadb >/dev/null 2>&1 && CLI=mariadb; ` +
			`RP="${MYSQL_ROOT_PASSWORD:-$MARIADB_ROOT_PASSWORD}"; ` +
			`Q="SELECT COUNT(*) FROM information_schema.tables WHERE table_schema NOT IN ('information_schema','performance_schema','mysql','sys')"; ` +
			`if MYSQL_PWD="$RP" "$CLI" -h127.0.0.1 -P3306 -uroot -e 'SELECT 1' >/dev/null 2>&1; then exec env MYSQL_PWD="$RP" "$CLI" -N -h127.0.0.1 -P3306 -uroot -e "$Q"; fi; ` +
			`if "$CLI" -h127.0.0.1 -P3306 -uroot -e 'SELECT 1' >/dev/null 2>&1; then exec "$CLI" -N -h127.0.0.1 -P3306 -uroot -e "$Q"; fi; ` +
			`if MYSQL_PWD="$RP" "$CLI" -uroot -e 'SELECT 1' >/dev/null 2>&1; then exec env MYSQL_PWD="$RP" "$CLI" -N -uroot -e "$Q"; fi; ` +
			`exec "$CLI" -N -uroot -e "$Q"`}
	case "mongodb":
		return []string{"/bin/sh", "-c", `mongosh --host 127.0.0.1 --quiet --eval 'db.adminCommand("listDatabases").databases.length' 2>/dev/null || mongo --host 127.0.0.1 --quiet --eval 'db.adminCommand("listDatabases").databases.length'`}
	}
	return []string{"/bin/sh", "-c", "echo 0"}
}

func dbSanitySummary(engine string, out []byte) string {
	n := strings.TrimSpace(string(out))
	switch engine {
	case "mongodb":
		if n == "" {
			n = "0"
		}
		return n + " databases"
	case "postgres":
		// F120: the Postgres query reports both figures, so the summary can say
		// which databases the tables were found in. Naming the database count
		// matters: "0 tables in 0 databases" reads as a broken probe, while a bare
		// "0 tables" read for years as a fact about the backup.
		tables, dbs, ok := parseKeyedCounts(n)
		if !ok {
			if n == "" {
				n = "0"
			}
			return n + " tables"
		}
		return plural(tables, "table") + " in " + plural(dbs, "database")
	default:
		if n == "" {
			n = "0"
		}
		return n + " tables"
	}
}

// parseKeyedCounts reads the "tables=N\ndatabases=M" the Postgres sanity query
// prints. Returns ok=false for anything else, so an unexpected shape falls back
// to the plain rendering rather than inventing numbers.
func parseKeyedCounts(s string) (tables, dbs int, ok bool) {
	seen := 0
	for _, line := range strings.Split(s, "\n") {
		k, v, found := strings.Cut(strings.TrimSpace(line), "=")
		if !found {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 0 {
			continue
		}
		switch strings.TrimSpace(k) {
		case "tables":
			tables, seen = n, seen|1
		case "databases":
			dbs, seen = n, seen|2
		}
	}
	return tables, dbs, seen == 3
}

// plural renders "1 table" / "13 tables" — English pluralisation kept in one
// place so a count and its noun can never disagree.
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}
