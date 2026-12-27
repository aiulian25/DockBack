package dockercli

import (
	"testing"

	"github.com/docker/docker/api/types"
)

// PostgreSQL 18's official image moved its data under the /var/lib/postgresql
// mount and says where in PGDATA. The rule has to follow the container.
func TestDatabaseDataDirFollowsTheContainer(t *testing.T) {
	cases := []struct {
		name   string
		engine string
		env    []string
		want   string
	}{
		{"PostgreSQL 18", "postgres", []string{"PG_MAJOR=18", "PGDATA=/var/lib/postgresql/18/docker"}, "/var/lib/postgresql/18/docker"},
		{"PostgreSQL 17", "postgres", []string{"PG_MAJOR=17", "PGDATA=/var/lib/postgresql/data"}, "/var/lib/postgresql/data"},
		{"no PGDATA", "postgres", []string{"POSTGRES_PASSWORD=x"}, "/var/lib/postgresql/data"},
		{"a relative PGDATA is not trusted", "postgres", []string{"PGDATA=data"}, "/var/lib/postgresql/data"},
		{"the last assignment wins, as in Docker", "postgres", []string{"PGDATA=/first", "PGDATA=/second/"}, "/second"},
		{"other engines ignore PGDATA", "mysql", []string{"PGDATA=/var/lib/postgresql/18/docker"}, "/var/lib/mysql"},
	}
	for _, c := range cases {
		if got := DatabaseDataDir(c.engine, c.env); got != c.want {
			t.Errorf("%s: DatabaseDataDir(%q, %v) = %q, want %q", c.name, c.engine, c.env, got, c.want)
		}
	}
}

// Immich's PostgreSQL image declares the official PostgreSQL 18+ directory and
// keeps its cluster inside the folder mounted at /var/lib/postgresql/data. A
// restore that trusted the declaration wrote the live cluster's raw files over
// the imported database.
func TestDatabaseDataDirOfFollowsTheMountTheClusterIsIn(t *testing.T) {
	declared19 := []string{"PG_MAJOR=19", "PGDATA=/var/lib/postgresql/19/docker"}
	at := func(destinations ...string) []types.MountPoint {
		points := make([]types.MountPoint, 0, len(destinations))
		for _, destination := range destinations {
			points = append(points, types.MountPoint{Destination: destination})
		}
		return points
	}
	cases := []struct {
		name   string
		engine string
		env    []string
		mounts []types.MountPoint
		want   string
	}{
		{"the declared directory, when a mount holds it", "postgres", declared19, at("/var/lib/postgresql"), "/var/lib/postgresql/19/docker"},
		{"the declared directory, when it is the mount", "postgres", []string{"PGDATA=/var/lib/postgresql/data"}, at("/var/lib/postgresql/data"), "/var/lib/postgresql/data"},
		{"the mount inside PostgreSQL's home, when none holds the declared directory", "postgres", declared19, at("/etc/localtime", "/var/lib/postgresql/data"), "/var/lib/postgresql/data"},
		{"the declared directory, with nothing mounted", "postgres", declared19, nil, "/var/lib/postgresql/19/docker"},
		{"the declared directory, when two mounts could be the cluster's", "postgres", declared19, at("/var/lib/postgresql/data", "/var/lib/postgresql/archive"), "/var/lib/postgresql/19/docker"},
		{"a directory declared outside PostgreSQL's home is the operator's choice", "postgres", []string{"PGDATA=/custom/pg"}, at("/var/lib/postgresql/data"), "/custom/pg"},
		{"other engines keep their conventional directory", "mysql", declared19, at("/var/lib/postgresql/data"), "/var/lib/mysql"},
	}
	for _, c := range cases {
		if got := DatabaseDataDirOf(c.engine, c.env, c.mounts); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
