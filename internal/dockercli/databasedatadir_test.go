package dockercli

import "testing"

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
