package backup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"dockback/internal/store"
)

// mkPlanBackup fabricates a stack backup row for the F82 plan tests, with a
// controllable image (data-tier detection) and extra manifest fields.
func mkPlanBackup(id, project, service, image, group string, created int64, man Manifest) *store.Backup {
	man.Service, man.ConsistencyGroup, man.Image = service, group, image
	mb, _ := json.Marshal(man)
	return &store.Backup{
		ID: id, Stack: project, TargetName: service, Status: "success",
		Verified: "verified", CreatedAt: created, ManifestJSON: string(mb),
	}
}

// F82: the plan mirrors RestoreStack exactly — same selection, same order
// (data tier first), same group semantics and errors.
func TestPlanStackFrom(t *testing.T) {
	rows := []*store.Backup{
		mkPlanBackup("a2", "blog", "app", "app:2", "", 2000, Manifest{Incremental: true, ChainDepth: 2}),
		mkPlanBackup("d1", "blog", "db", "postgres:16", "", 1500, Manifest{}),
		mkPlanBackup("a1", "blog", "app", "app:1", "", 1000, Manifest{}),
		mkPlanBackup("x1", "other", "web", "web:1", "", 900, Manifest{}), // different stack
	}

	plan, _, err := planStackFrom(rows, "blog", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 2 {
		t.Fatalf("want 2 services, got %d: %+v", len(plan), plan)
	}

	// Regression (cross-host CommaFeed failure): a database service whose IMAGE
	// name doesn't look like a DB must still restore first when its backup
	// carries database dumps — the manifest is ground truth for the data tier.
	rows4 := []*store.Backup{
		mkPlanBackup("cf1", "feeds", "app", "example/feedapp:1", "", 200, Manifest{}),
		mkPlanBackup("cf2", "feeds", "db", "example/feed-db:1", "", 100, // no "postgres" in the name
			Manifest{Databases: []DBDump{{Service: "db", Engine: "postgres", Path: "db/db.dump"}}}),
	}
	plan4, _, err := planStackFrom(rows4, "feeds", "")
	if err != nil {
		t.Fatal(err)
	}
	if plan4[0].Service != "db" || !plan4[0].DataTier {
		t.Fatalf("a dump-carrying service must be data-tier and restore FIRST, got order %s → %s", plan4[0].Service, plan4[1].Service)
	}

	// The observed production case: the DB backup has NO dumps (captured while
	// stopped / no dump CLI → raw files) AND a non-DB image name — only the
	// SERVICE/TARGET NAME says database. It must still restore first.
	rows5 := []*store.Backup{
		mkPlanBackup("nf1", "feeds2", "commafeed", "example/feedapp:1", "", 200, Manifest{}),
		mkPlanBackup("nf2", "feeds2", "postgresql", "example/custom:1", "", 100, Manifest{}), // no dumps, generic image
	}
	plan5, _, err := planStackFrom(rows5, "feeds2", "")
	if err != nil {
		t.Fatal(err)
	}
	if plan5[0].Service != "postgresql" || !plan5[0].DataTier {
		t.Fatalf("a db-NAMED service must restore first even with no dumps and a generic image, got %s → %s", plan5[0].Service, plan5[1].Service)
	}
	// Data tier first — the same order RestoreStack executes.
	if plan[0].Service != "db" || !plan[0].DataTier || plan[0].Order != 1 {
		t.Fatalf("db must be first: %+v", plan[0])
	}
	if plan[1].Service != "app" || plan[1].Order != 2 {
		t.Fatalf("app must be second: %+v", plan[1])
	}
	// Newest per service, with its chips.
	if plan[1].BackupID != "a2" || !plan[1].Incremental {
		t.Fatalf("app must plan its newest (incremental) backup: %+v", plan[1])
	}
	if plan[0].Verified != "verified" || plan[0].CreatedAt != 1500 {
		t.Fatalf("db row fields not carried: %+v", plan[0])
	}

	// Partial (F83): only UNCOVERED skips flag the entry.
	rows2 := []*store.Backup{
		mkPlanBackup("c1", "blog2", "covered", "app:1", "", 100, Manifest{SkippedMounts: []SkippedMount{{Destination: "/u", CoveredBy: "srv"}}}),
		mkPlanBackup("u1", "blog2", "uncov", "app:1", "", 100, Manifest{SkippedMounts: []SkippedMount{{Destination: "/media"}}}),
	}
	plan2, _, err := planStackFrom(rows2, "blog2", "")
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]StackPlanEntry{}
	for _, p := range plan2 {
		byName[p.Service] = p
	}
	if byName["covered"].Partial {
		t.Fatal("covered-only skips must not flag the plan entry as partial")
	}
	if !byName["uncov"].Partial {
		t.Fatal("an uncovered skip must flag the plan entry as partial")
	}

	// Group semantics: the same named error selectStackServicesFrom raises.
	rows3 := []*store.Backup{
		mkPlanBackup("g1", "blog3", "app", "app:1", "g9", 100, Manifest{}),
		mkPlanBackup("g2", "blog3", "db", "postgres:16", "", 90, Manifest{}),
	}
	if _, _, err := planStackFrom(rows3, "blog3", "g9"); err == nil || err.Error() != `no backup in group g9 for service "db"` {
		t.Fatalf("plan must surface the exact group selection error, got %v", err)
	}
}

// The observed production log, verbatim: the APP image's TAG names its DB
// backend ("athou/commafeed:latest-postgresql") — it must NOT rank as a
// database, and the dump-carrying postgres service must restore first.
func TestPlanOrderTagFalsePositive(t *testing.T) {
	rows := []*store.Backup{
		mkPlanBackup("t1", "cf", "commafeed", "athou/commafeed:latest-postgresql", "", 200, Manifest{}),
		mkPlanBackup("t2", "cf", "postgresql", "postgres:16", "", 100,
			Manifest{Databases: []DBDump{{Service: "postgresql", Engine: "postgres", Path: "db/postgresql.dump"}}}),
	}
	plan, _, err := planStackFrom(rows, "cf", "")
	if err != nil {
		t.Fatal(err)
	}
	if plan[0].Service != "postgresql" {
		t.Fatalf("dump-carrying DB must restore before the tag-false-positive app: got %s → %s", plan[0].Service, plan[1].Service)
	}
	if plan[1].DataTier {
		t.Fatalf("an app with a db-flavored TAG must not be data-tier: %+v", plan[1])
	}
}

// Image heuristic matches the REPOSITORY only — tags never classify.
func TestIsDataImageRepoOnly(t *testing.T) {
	yes := []string{"postgres:16", "postgres", "library/mysql:8", "registry.example:5000/custom-postgres:1", "ghcr.io/acme/immich-postgres:v1", "redis:7-alpine"}
	no := []string{"athou/commafeed:latest-postgresql", "example/app:mysql", "ghcr.io/acme/web:redis-flavor", "nginx:1"}
	for _, i := range yes {
		if !isDataImage(i) {
			t.Errorf("%q should match (repo names a DB engine)", i)
		}
	}
	for _, i := range no {
		if isDataImage(i) {
			t.Errorf("%q must NOT match (only the tag names a DB)", i)
		}
	}
}

// Name-based data-tier hint: db-ish names match, app names don't.
func TestIsDataServiceName(t *testing.T) {
	yes := []string{"postgresql", "postgres", "CommaFeed-DB", "app_db", "mariadb", "influxdb", "appdb", "redis-cache" /* prefix */, "db"}
	no := []string{"commafeed", "web", "nginx", "adguard", "traefik", "dashboard", ""}
	for _, n := range yes {
		if !isDataServiceName(n) {
			t.Errorf("%q should be detected as a data service", n)
		}
	}
	for _, n := range no {
		if isDataServiceName(n) {
			t.Errorf("%q must NOT be detected as a data service", n)
		}
	}
}

// F82/F81: ONE resolution shared by the plan preview and the real
// reconstruction — recorded dir, base-dir fallback, prefix remap.
func TestResolveStackDir(t *testing.T) {
	cases := []struct {
		name                                       string
		workingDir, svc, base, fromPath, toPath, w string
	}{
		{"recorded dir wins", "/opt/docker/blog", "blog", "/ignored", "", "", "/opt/docker/blog"},
		{"fallback base/name", "", "app1", "/opt/docker", "", "", "/opt/docker/app1"},
		{"fallback trims trailing slash", "", "app1", "/opt/docker/", "", "", "/opt/docker/app1"},
		{"nothing known", "", "app1", "", "", "", ""},
		{"no name no dir", "", "", "/opt/docker", "", "", ""},
		{"remap recorded dir", "/opt/docker/blog", "blog", "", "/opt/docker", "/opt/stacks", "/opt/stacks/blog"},
		{"remap fallback dir", "", "app1", "/opt/docker", "/opt/docker", "/opt/stacks", "/opt/stacks/app1"},
		{"remap non-matching untouched", "/srv/blog", "blog", "", "/opt/docker", "/opt/stacks", "/srv/blog"},
		{"remap sibling untouched", "/opt/dockerx/blog", "blog", "", "/opt/docker", "/opt/stacks", "/opt/dockerx/blog"},
		{"equal bases no-op", "/opt/docker/blog", "blog", "", "/opt/docker", "/opt/docker", "/opt/docker/blog"},
	}
	for _, c := range cases {
		if got := ResolveStackDir(c.workingDir, c.svc, c.base, c.fromPath, c.toPath); got != c.w {
			t.Errorf("%s: got %q, want %q", c.name, got, c.w)
		}
	}
}

// FIX-029. The preview and the restore order a stack by the same dependencies.
// Where the restore would have to open an archive to learn them, the preview
// says its order is provisional instead of showing another order as final.

func orderOf(t *testing.T, rows []*store.Backup, project string) []string {
	t.Helper()
	plan, _, err := planStackFrom(rows, project, "")
	if err != nil {
		t.Fatal(err)
	}
	order := make([]string, 0, len(plan))
	for _, entry := range plan {
		order = append(order, entry.Service)
	}
	return order
}

// restoreOrderOf is the order the restore reaches for the same rows, as far as
// it can without an archive.
func restoreOrderOf(t *testing.T, rows []*store.Backup, project string) []string {
	t.Helper()
	byService, err := selectStackServicesFrom(rows, project, "")
	if err != nil {
		t.Fatal(err)
	}
	fillDependsOnFromManifests(byService)
	order := []string{}
	for _, service := range topoOrder(byService) {
		order = append(order, service.service)
	}
	return order
}

func TestThePreviewUsesTheComposeDependenciesRecordedWithTheBackup(t *testing.T) {
	declared := map[string][]string{"alpha": {"zulu"}}
	rows := []*store.Backup{
		mkPlanBackup("a1", "site", "alpha", "app:1", "", 2000, Manifest{HasOriginalCompose: true, ComposeDependsOn: declared}),
		mkPlanBackup("z1", "site", "zulu", "app:1", "", 1900, Manifest{HasOriginalCompose: true, ComposeDependsOn: declared}),
	}

	preview := orderOf(t, rows, "site")

	if strings.Join(preview, ",") != "zulu,alpha" {
		t.Fatalf("alpha depends on zulu, so zulu is first: %v", preview)
	}
	if restore := restoreOrderOf(t, rows, "site"); strings.Join(restore, ",") != strings.Join(preview, ",") {
		t.Errorf("preview %v and restore %v must agree", preview, restore)
	}
	if note := stackOrderNoteFrom(rows, "site", ""); note != "" {
		t.Errorf("an order both sides reach from the manifests is not provisional: %q", note)
	}
}

func TestThePreviewSaysWhenOnlyTheArchiveKnowsTheOrder(t *testing.T) {
	rows := []*store.Backup{
		mkPlanBackup("a1", "site", "alpha", "app:1", "", 2000, Manifest{HasOriginalCompose: true}),
		mkPlanBackup("z1", "site", "zulu", "app:1", "", 1900, Manifest{HasOriginalCompose: true}),
	}

	if note := stackOrderNoteFrom(rows, "site", ""); note != StackOrderProvisional {
		t.Fatalf("earlier backups hold the compose file only inside the archive: %q", note)
	}
	if preview := orderOf(t, rows, "site"); strings.Join(preview, ",") != "alpha,zulu" {
		t.Errorf("the provisional order is the one by name: %v", preview)
	}
}

func TestAnOrderThatNeedsNoArchiveIsFinal(t *testing.T) {
	cases := map[string][]*store.Backup{
		"dependency labels are present": {
			mkPlanBackup("a1", "site", "alpha", "app:1", "", 2000, Manifest{DependsOn: []string{"zulu"}, HasOriginalCompose: true}),
			mkPlanBackup("z1", "site", "zulu", "app:1", "", 1900, Manifest{HasOriginalCompose: true}),
		},
		"no compose file was captured at all": {
			mkPlanBackup("a1", "site", "alpha", "app:1", "", 2000, Manifest{}),
			mkPlanBackup("z1", "site", "zulu", "app:1", "", 1900, Manifest{}),
		},
		"a stack of one service": {
			mkPlanBackup("a1", "site", "alpha", "app:1", "", 2000, Manifest{HasOriginalCompose: true}),
		},
	}
	for name, rows := range cases {
		if note := stackOrderNoteFrom(rows, "site", ""); note != "" {
			t.Errorf("%s: the restore opens no archive for its order, so the preview is final: %q", name, note)
		}
		if preview, restore := orderOf(t, rows, "site"), restoreOrderOf(t, rows, "site"); strings.Join(preview, ",") != strings.Join(restore, ",") {
			t.Errorf("%s: preview %v, restore %v", name, preview, restore)
		}
	}
}

func TestADependencyCycleInTheComposeFileStillGivesOneOrder(t *testing.T) {
	declared := map[string][]string{"alpha": {"zulu"}, "zulu": {"alpha"}}
	rows := []*store.Backup{
		mkPlanBackup("a1", "site", "alpha", "app:1", "", 2000, Manifest{ComposeDependsOn: declared}),
		mkPlanBackup("z1", "site", "zulu", "app:1", "", 1900, Manifest{ComposeDependsOn: declared}),
	}

	preview, restore := orderOf(t, rows, "site"), restoreOrderOf(t, rows, "site")
	if len(preview) != 2 || strings.Join(preview, ",") != strings.Join(restore, ",") {
		t.Errorf("a cycle must not drop a service or split the two orders: preview %v, restore %v", preview, restore)
	}
}

func TestCaptureRecordsWhatTheComposeFilesDeclare(t *testing.T) {
	work := t.TempDir()
	folder := filepath.Join(work, "config", "original-compose")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"docker-compose.yml": "services:\n  alpha:\n    image: app\n    depends_on: [zulu]\n  zulu:\n    image: db\n",
		"override.yml":       "services:\n  alpha:\n    depends_on:\n      cache:\n        condition: service_healthy\n",
		stackEnvArchiveName:  "SECRET=1\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(folder, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	declared := composeDependenciesIn(work)

	alpha := declared["alpha"]
	sort.Strings(alpha)
	if strings.Join(alpha, ",") != "cache,zulu" || len(declared) != 1 {
		t.Errorf("declared = %v", declared)
	}
	if composeDependenciesIn(t.TempDir()) != nil {
		t.Error("no captured compose file means nothing is recorded")
	}
}
