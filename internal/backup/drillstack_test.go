package backup

import (
	"slices"
	"testing"

	"dockback/internal/store"
)

const (
	drilledAt       = 1000
	sameSnapshot    = "snapshot-a"
	anotherSnapshot = "snapshot-b"
)

func backupOf(id, service string, createdAt int64, snapshot string, dependsOn ...string) drillCompanion {
	return drillCompanion{
		backup: &store.Backup{ID: id, CreatedAt: createdAt},
		man:    &Manifest{BackupID: id, Service: service, ConsistencyGroup: snapshot, DependsOn: dependsOn},
	}
}

func idsOfCompanions(companions []drillCompanion) []string {
	var ids []string
	for _, companion := range companions {
		ids = append(ids, companion.backup.ID)
	}
	return ids
}

func TestCompanionsStartBeforeWhatNeedsThem(t *testing.T) {
	app := backupOf("app", "app", drilledAt, "", "api", "cache")
	history := []drillCompanion{
		app,
		backupOf("api", "api", drilledAt, "", "db"),
		backupOf("cache", "cache", drilledAt, ""),
		backupOf("db", "db", drilledAt, ""),
		backupOf("unrelated", "mailer", drilledAt, ""),
	}

	ordered, missing := companionsFor(app.backup, app.man, history)

	if missing != "" {
		t.Fatalf("%s was reported missing", missing)
	}
	if got, want := idsOfCompanions(ordered), []string{"db", "api", "cache"}; !slices.Equal(got, want) {
		t.Errorf("boot order %v, want %v", got, want)
	}
}

func TestACompanionComesFromTheSameSnapshotAndOtherwiseTheClosestInTime(t *testing.T) {
	app := backupOf("app", "app", drilledAt, sameSnapshot, "db", "cache")
	history := []drillCompanion{
		backupOf("db-newest", "db", drilledAt+900, anotherSnapshot),
		backupOf("db-of-the-snapshot", "db", drilledAt-5, sameSnapshot),
		backupOf("cache-far", "cache", drilledAt+800, ""),
		backupOf("cache-near", "cache", drilledAt-30, ""),
	}

	ordered, _ := companionsFor(app.backup, app.man, history)

	if got, want := idsOfCompanions(ordered), []string{"db-of-the-snapshot", "cache-near"}; !slices.Equal(got, want) {
		t.Errorf("chose %v, want %v", got, want)
	}
}

func TestAServiceWithNoBackupIsNamedAndNothingIsBooted(t *testing.T) {
	app := backupOf("app", "app", drilledAt, "", "api")
	history := []drillCompanion{backupOf("api", "api", drilledAt, "", "db")}

	ordered, missing := companionsFor(app.backup, app.man, history)

	if missing != "db" || len(ordered) != 0 {
		t.Errorf("missing %q with %v to boot, want db and nothing", missing, idsOfCompanions(ordered))
	}
}

func TestServicesThatDependOnEachOtherAreEachBootedOnce(t *testing.T) {
	app := backupOf("app", "app", drilledAt, "", "db")
	history := []drillCompanion{backupOf("db", "db", drilledAt, "", "app", "db")}

	ordered, missing := companionsFor(app.backup, app.man, history)

	if missing != "" || !slices.Equal(idsOfCompanions(ordered), []string{"db"}) {
		t.Errorf("missing %q, booting %v; want only db", missing, idsOfCompanions(ordered))
	}
}

func TestDependenciesComeFromTheComposeFilesWhenTheContainerRecordedNone(t *testing.T) {
	man := &Manifest{Service: "app", ComposeDependsOn: map[string][]string{"app": {"db"}, "db": nil}}

	if got := dependenciesOf(man); !slices.Equal(got, []string{"db"}) {
		t.Errorf("dependencies %v, want [db]", got)
	}
}

func TestAContainerAnswersToItsServiceItsNameAndItsRecordedNames(t *testing.T) {
	recorded := []byte(`{"Config":{"Hostname":"pg-host"},"NetworkSettings":{"Networks":{"stack_default":{"Aliases":["postgres","database"]}}}}`)
	man := &Manifest{Service: "postgres", TargetName: "stack-postgres-1"}

	got := drillAliases(man, recorded)

	if want := []string{"postgres", "stack-postgres-1", "pg-host", "database"}; !slices.Equal(got, want) {
		t.Errorf("aliases %v, want %v", got, want)
	}
}

func TestOnlyADumpedDatabasesOwnFolderIsEmptiedBeforeACompanionStarts(t *testing.T) {
	man := &Manifest{Databases: []DBDump{
		{Engine: "postgres", DataDir: "/var/lib/postgresql/data"},
		{Engine: engineRedis, DataDir: "/data"},
		{Engine: "mysql", DataDir: "/somewhere/not/restored"},
	}}
	material := &drillMaterial{volumes: "spooled-payload", plan: drillPlan{directories: []string{"/var/lib/postgresql", "/data"}}}

	if got, want := dumpedDataDirs(man, material), []string{"/var/lib/postgresql/data"}; !slices.Equal(got, want) {
		t.Errorf("emptied %v, want %v", got, want)
	}
	material.volumes = ""
	if got := dumpedDataDirs(man, material); len(got) != 0 {
		t.Errorf("emptied %v although no payload was put in place", got)
	}
}
