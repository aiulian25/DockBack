package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// PostgreSQL 18's official image keeps its data in /var/lib/postgresql/18/docker,
// under a mount of /var/lib/postgresql, no longer in /var/lib/postgresql/data. A
// restore of such a container imported the dump cleanly and then wrote the source
// cluster's raw files over it, because neither the capture nor the restore knew
// the data was inside that mount; PostgreSQL then could not read its own catalog.

const (
	postgres18Mount   = "/var/lib/postgresql"
	postgres18DataDir = "/var/lib/postgresql/18/docker"
	initScriptsMount  = "/docker-entrypoint-initdb.d"
)

var postgres18Env = []string{"PG_MAJOR=18", "PGDATA=" + postgres18DataDir, "POSTGRES_PASSWORD=x"}

func TestDataMountForFindsTheMountTheDataLivesIn(t *testing.T) {
	cases := []struct {
		name         string
		dataDir      string
		destinations []string
		want         string
	}{
		{"PostgreSQL 18: the data is a folder inside the mount", postgres18DataDir, []string{initScriptsMount, postgres18Mount}, postgres18Mount},
		{"PostgreSQL 17: the mount is the data directory", "/var/lib/postgresql/data", []string{"/var/lib/postgresql/data"}, "/var/lib/postgresql/data"},
		{"the closest mount above wins", postgres18DataDir, []string{"/var/lib", postgres18Mount}, postgres18Mount},
		{"a sibling with a longer name does not hold it", postgres18DataDir, []string{"/var/lib/postgresql-old"}, postgres18DataDir},
		{"no mount holds it", postgres18DataDir, []string{initScriptsMount}, postgres18DataDir},
		{"no data directory", "", []string{postgres18Mount}, ""},
	}
	for _, c := range cases {
		if got := dataMountFor(c.dataDir, c.destinations); got != c.want {
			t.Errorf("%s: dataMountFor(%q, %v) = %q, want %q", c.name, c.dataDir, c.destinations, got, c.want)
		}
	}
}

func TestAPostgres18MountIsLeftOutOfTheCapture(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	e := &Engine{Store: st, Log: func(string, string, string) {}}
	insp := types.ContainerJSON{
		ContainerJSONBase: &types.ContainerJSONBase{Name: "/wiki-db"},
		Config:            &container.Config{Image: "postgres:18", Env: postgres18Env},
		Mounts: []types.MountPoint{
			{Type: "bind", Source: "/srv/wiki/db", Destination: postgres18Mount},
			{Type: "bind", Source: "/srv/wiki/init", Destination: initScriptsMount},
		},
	}
	// The selection saved before this was understood held the data mount.
	e.saveMountSelection("node1", "wiki-db", []string{postgres18Mount, initScriptsMount}, nil)

	dataDir := dockercli.DatabaseDataDir("postgres", insp.Config.Env)
	dests, _, skipped := e.selectMounts(context.Background(), nil, insp, Options{NodeID: "node1"}, "id", dumpOfEngine(dataDir))

	if slices.Contains(dests, postgres18Mount) {
		t.Fatalf("the live cluster's raw files would be captured beside the dump: %v", dests)
	}
	if !slices.Contains(dests, initScriptsMount) {
		t.Fatalf("the init scripts must still be captured: %v", dests)
	}
	for _, s := range skipped {
		if s.Destination == postgres18Mount {
			t.Fatalf("the data mount is captured by the dump, not a gap to report: %+v", s)
		}
	}
}

// entryNamesOf lists an archive's entry names, in order.
func entryNamesOf(t *testing.T, archive io.Reader) []string {
	t.Helper()
	var names []string
	tr := tar.NewReader(archive)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return names
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, hdr.Name)
	}
}

// A backup taken before this fix carries the PostgreSQL 18 cluster's raw files.
// What the restore puts back after the import must leave every one of them out.
func TestARestoreNeverWritesRawPostgres18FilesOverTheImport(t *testing.T) {
	man := &Manifest{Volumes: []VolumeRef{
		{Destination: postgres18Mount, Type: "bind"},
		{Destination: initScriptsMount, Type: "bind"},
	}}
	dataPrefix, anyLeft := sideMountsAfterImport(man, dockercli.DatabaseDataDir("postgres", postgres18Env))
	if !anyLeft {
		t.Fatal("the init scripts are a mount besides the data mount")
	}
	if dataPrefix != strings.Trim(postgres18Mount, "/") {
		t.Fatalf("the restore must leave out all of %s, got %q", postgres18Mount, dataPrefix)
	}
	archive := tarOf(t, map[string]string{
		"var/lib/postgresql/18/docker/base/16384/1259": "catalog",
		"var/lib/postgresql/18/docker/pg_xact/0000":    "commit log",
		"var/lib/postgresql/18/docker/PG_VERSION":      "18",
		"docker-entrypoint-initdb.d/init.sql":          "select 1;",
	})
	var kept bytes.Buffer
	if _, err := copyTarWithout(bytes.NewReader(archive), &kept, dataPrefix); err != nil {
		t.Fatal(err)
	}
	if got := entryNamesOf(t, &kept); !slices.Equal(got, []string{"docker-entrypoint-initdb.d/init.sql"}) {
		t.Fatalf("written after the import: %v, want only the init script", got)
	}
}

// The same backup, but the data mount is the only mount: nothing is written after
// the import at all.
func TestAPostgres18BackupWithOnlyTheDataMountWritesNothingAfterTheImport(t *testing.T) {
	man := &Manifest{Volumes: []VolumeRef{{Destination: postgres18Mount, Type: "volume"}}}
	if prefix, anyLeft := sideMountsAfterImport(man, dockercli.DatabaseDataDir("postgres", postgres18Env)); anyLeft {
		t.Fatalf("with %s treated as the data mount there is nothing besides it to restore, got %q", postgres18Mount, prefix)
	}
}

// Immich's PostgreSQL container mounts its data at /var/lib/postgresql/data, and
// the image declares a volume at /var/lib/postgresql above it. An archive of the
// outer mount walks into the inner one, so the dump stands for both.
func TestMountsHoldingNamesEveryMountTheDataLiesIn(t *testing.T) {
	cases := []struct {
		name         string
		dataDir      string
		destinations []string
		want         []string
	}{
		{"the data's own mount and the volume declared above it", "/var/lib/postgresql/data/19", []string{"/etc/localtime", "/var/lib/postgresql", "/var/lib/postgresql/data"}, []string{"/var/lib/postgresql", "/var/lib/postgresql/data"}},
		{"the mount the data directory is", "/var/lib/postgresql/data", []string{"/var/lib/postgresql/data", "/docker-entrypoint-initdb.d"}, []string{"/var/lib/postgresql/data"}},
		{"a sibling whose name only starts the same is not a holder", "/var/lib/postgresql/data", []string{"/var/lib/postgresql/dat"}, nil},
		{"no mount holds it", "/var/lib/postgresql/19/docker", []string{"/backups"}, nil},
		{"no data directory", "", []string{"/var/lib/postgresql"}, nil},
	}
	for _, c := range cases {
		if got := mountsHolding(c.dataDir, c.destinations); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
