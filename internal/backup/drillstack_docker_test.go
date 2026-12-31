package backup

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"

	"dockback/internal/dockercli"
)

// Issue 4. An application that reads its database's address from a mounted
// settings file and exits when it cannot reach the database: the shape of a
// photo server beside its PostgreSQL. Drilled alone it can only exit; drilled
// beside its database, booted from the database's own backup, it comes up and
// reads the rows the dump holds.

const (
	galleryNode        = "this-machine"
	galleryStack       = "gallery"
	galleryImage       = "postgres:16-alpine"
	galleryPassword    = "only-for-this-test"
	galleryDumpStaged  = "db_db.sql"
	galleryDumpMember  = "db/db.sql"
	gallerySettings    = "/gallery.conf"
	galleryBootWait    = 8
	galleryTimeout     = 5 * time.Minute
	galleryDrillPrefix = "dockback-drill-"
	gallerySeed        = `psql -v ON_ERROR_STOP=1 -U postgres -c "CREATE DATABASE gallery" && ` +
		`psql -v ON_ERROR_STOP=1 -U postgres -d gallery -c "CREATE TABLE photos(id int primary key); INSERT INTO photos VALUES (1),(2),(3)"`
	// Exits 2 unless the database named in the settings file answers with the
	// three rows of the backup, and then stays up.
	galleryAppScript = `host=$(cat ` + gallerySettings + `); ` +
		`n=$(PGPASSWORD=` + galleryPassword + ` psql -h "$host" -U postgres -d gallery -tAc "select count(*) from photos") || exit 2; ` +
		`[ "$n" = 3 ] || exit 3; exec sleep 300`
)

// dumpOfASeededDatabase runs a real PostgreSQL, puts three rows in it, and
// returns its dump as a backup takes it.
func dumpOfASeededDatabase(t *testing.T, ctx context.Context, cli *client.Client) []byte {
	t.Helper()
	created, err := cli.ContainerCreate(ctx,
		&container.Config{Image: galleryImage, Env: []string{"POSTGRES_PASSWORD=" + galleryPassword}},
		&container.HostConfig{NetworkMode: "none"}, nil, nil, "")
	if err != nil {
		t.Skipf("%s cannot be run here: %v", galleryImage, err)
	}
	t.Cleanup(func() {
		_ = cli.ContainerRemove(context.Background(), created.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
	})
	if err := cli.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := dockercli.WaitForDB(ctx, cli, created.ID, "postgres"); err != nil {
		t.Fatal(err)
	}
	if out, err := dockercli.ExecCapture(ctx, cli, created.ID, []string{"sh", "-c", gallerySeed}); err != nil {
		t.Fatalf("seeding: %v\n%s", err, out)
	}
	dump, err := dockercli.ExecCapture(ctx, cli, created.ID, []string{"pg_dumpall", "-U", "postgres"})
	if err != nil {
		t.Fatalf("dumping: %v", err)
	}
	return dump
}

func recordedConfig(t *testing.T, config *container.Config) []byte {
	t.Helper()
	recorded, err := json.Marshal(types.ContainerJSON{Config: config})
	if err != nil {
		t.Fatal(err)
	}
	return recorded
}

// galleryOnThisMachine is an engine whose node is the local Docker daemon.
func galleryOnThisMachine(t *testing.T) (*Engine, *client.Client) {
	t.Helper()
	cli := redactionClient(t)
	e := synthEngine(t)
	e.Reg = dockercli.NewRegistry()
	e.Reg.Set(dockercli.NodeConn{ID: galleryNode, Transport: dockercli.TransportLocalProxy, Address: overTCP(t, cli.DaemonHost())})
	t.Cleanup(func() { e.Reg.Remove(galleryNode) })
	dockercli.SetDrillBootWait(galleryBootWait)
	t.Cleanup(func() { dockercli.SetDrillBootWait(0) })
	return e, cli
}

func packTheDatabase(t *testing.T, e *Engine, dump []byte) {
	t.Helper()
	man := &Manifest{
		BackupID: "gallery-db", NodeID: galleryNode, TargetName: "gallery-db-1", Stack: galleryStack, Service: "db", Image: galleryImage,
		Databases: []DBDump{{Service: "db", Engine: "postgres", Path: galleryDumpMember, Bytes: int64(len(dump))}},
	}
	members := map[string][]byte{
		"inspect.json":    recordedConfig(t, &container.Config{Env: []string{"POSTGRES_PASSWORD=" + galleryPassword}}),
		galleryDumpStaged: dump,
	}
	if _, err := TestOnlyPackedBackup(e, man, members); err != nil {
		t.Fatal(err)
	}
}

// drillTheApp packs the application's backup and drills it.
func drillTheApp(t *testing.T, ctx context.Context, e *Engine) (bool, string) {
	t.Helper()
	man := &Manifest{
		BackupID: "gallery-app", NodeID: galleryNode, TargetName: "gallery-app-1", Stack: galleryStack, Service: "app", Image: galleryImage,
		DependsOn: []string{"db"},
		Volumes: []VolumeRef{{
			Destination: gallerySettings, Type: "bind", Source: "/srv/gallery/gallery.conf",
			Kind: dockercli.MountKindFile, Archive: settingsFileMember, Mode: "644",
		}},
	}
	members := map[string][]byte{
		"inspect.json":       recordedConfig(t, &container.Config{Entrypoint: []string{"sh", "-c"}, Cmd: []string{galleryAppScript}}),
		settingsFileStagedAs: []byte("db\n"),
	}
	packed, err := TestOnlyPackedBackup(e, man, members)
	if err != nil {
		t.Fatal(err)
	}
	return e.DrillBackup(ctx, packed)
}

// nothingOfADrillIsLeft fails the test for a container or a network a drill
// made and did not remove.
func nothingOfADrillIsLeft(t *testing.T, ctx context.Context, cli *client.Client) {
	t.Helper()
	named := filters.NewArgs(filters.Arg("name", galleryDrillPrefix))
	containers, err := cli.ContainerList(ctx, container.ListOptions{All: true, Filters: named})
	if err != nil {
		t.Fatal(err)
	}
	for _, left := range containers {
		t.Errorf("the drill left the container %v", left.Names)
	}
	networks, err := cli.NetworkList(ctx, network.ListOptions{Filters: named})
	if err != nil {
		t.Fatal(err)
	}
	for _, left := range networks {
		t.Errorf("the drill left the network %s", left.Name)
	}
}

func TestADrillBootsTheDatabaseAnApplicationNeedsBesideIt(t *testing.T) {
	e, cli := galleryOnThisMachine(t)
	ctx, cancel := context.WithTimeout(context.Background(), galleryTimeout)
	defer cancel()
	packTheDatabase(t, e, dumpOfASeededDatabase(t, ctx, cli))

	passed, summary := drillTheApp(t, ctx, e)

	if !passed {
		t.Fatalf("the drill failed an application whose database has a backup: %s", summary)
	}
	if !strings.Contains(summary, "beside db") {
		t.Errorf("the summary does not say what was booted beside it: %s", summary)
	}
	nothingOfADrillIsLeft(t, ctx, cli)
}

// The control: with no backup of the database to boot, the same application
// can only exit, and the result says why it was booted alone.
func TestADrillSaysWhyAnApplicationWasBootedWithoutWhatItNeeds(t *testing.T) {
	e, cli := galleryOnThisMachine(t)
	ctx, cancel := context.WithTimeout(context.Background(), galleryTimeout)
	defer cancel()

	passed, summary := drillTheApp(t, ctx, e)

	if passed {
		t.Fatalf("an application that exits without its database passed: %s", summary)
	}
	if !strings.Contains(summary, "db has no backup") {
		t.Errorf("the failure does not say which service had no backup: %s", summary)
	}
	nothingOfADrillIsLeft(t, ctx, cli)
}
