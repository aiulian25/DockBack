package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dockback/internal/backup"
	"dockback/internal/config"
	"dockback/internal/dockercli"
	"dockback/internal/notify"
	"dockback/internal/store"
)

// TestMissingTargetAction covers the F13 auto-clean threshold: a target is only
// removed once it has been missing for the configured grace period, the
// first-seen timestamp is recorded on first sighting, and days<=0 never removes.
func TestMissingTargetAction(t *testing.T) {
	const day = int64(86400)
	now := int64(1_000_000_000)

	// First sighting: record `now`, don't remove yet.
	if first, remove := missingTargetAction(0, 3, now); first != now || remove {
		t.Fatalf("first sighting: first=%d remove=%v; want first=%d remove=false", first, remove, now)
	}

	// Seen 2 days ago, 3-day grace: still within the window → keep.
	if first, remove := missingTargetAction(now-2*day, 3, now); remove || first != now-2*day {
		t.Fatalf("within grace: first=%d remove=%v; want keep", first, remove)
	}

	// Seen 3 days ago, 3-day grace: threshold reached → remove.
	if _, remove := missingTargetAction(now-3*day, 3, now); !remove {
		t.Fatal("at threshold: should auto-remove")
	}

	// Seen long ago but auto-clean disabled (0 days) → never remove.
	if _, remove := missingTargetAction(now-30*day, 0, now); remove {
		t.Fatal("days=0 must never auto-remove")
	}
}

// TestScheduledBackupOptions verifies a scheduled run reuses a container's
// remembered manual choices (compression / app-native export / save image),
// falling back to balanced/off when nothing is stored (F3).
func TestScheduledBackupOptions(t *testing.T) {
	s := &Server{store: testStore(t)}
	dests := []string{"d1", "d2"}

	// No stored options → defaults, destinations kept explicit.
	o := s.scheduledBackupOptions("n1", "cid1", "web", dests)
	if o.Compression != "balanced" || o.AppExport || o.SaveImage {
		t.Fatalf("defaults: got compression=%q appExport=%v saveImage=%v", o.Compression, o.AppExport, o.SaveImage)
	}
	if !o.DestinationsExplicit || len(o.Destinations) != 2 {
		t.Fatalf("destinations must stay explicit: explicit=%v n=%d", o.DestinationsExplicit, len(o.Destinations))
	}
	if o.NodeID != "n1" || o.ContainerID != "cid1" {
		t.Fatalf("node/container not set: %q/%q", o.NodeID, o.ContainerID)
	}
	if o.IncludeMounts != nil {
		t.Fatalf("IncludeMounts must be nil (remembered/default): %v", o.IncludeMounts)
	}

	// Persist a manual selection, then confirm the scheduler honors it.
	js, _ := json.Marshal(backup.SavedBackupOptions{Compression: "xz", AppExport: true, SaveImage: true})
	if err := s.store.SetSetting(backup.BackupOptionsKey("n1", "web"), string(js)); err != nil {
		t.Fatal(err)
	}
	o = s.scheduledBackupOptions("n1", "cid1", "web", dests)
	if o.Compression != "xz" || !o.AppExport || !o.SaveImage {
		t.Fatalf("remembered: got compression=%q appExport=%v saveImage=%v", o.Compression, o.AppExport, o.SaveImage)
	}

	// A different container on the same node is unaffected (keyed by name).
	if o2 := s.scheduledBackupOptions("n1", "cid2", "db", dests); o2.Compression != "balanced" || o2.AppExport || o2.SaveImage {
		t.Fatalf("unrelated container leaked options: %+v", o2)
	}

	// A stored record with an empty compression keeps the balanced default.
	js2, _ := json.Marshal(backup.SavedBackupOptions{Compression: "", AppExport: true})
	_ = s.store.SetSetting(backup.BackupOptionsKey("n1", "cache"), string(js2))
	if o3 := s.scheduledBackupOptions("n1", "cid3", "cache", dests); o3.Compression != "balanced" || !o3.AppExport {
		t.Fatalf("empty compression should keep balanced: %+v", o3)
	}
}

func TestScheduleDue(t *testing.T) {
	sc := Schedule{Enabled: true, Kind: "daily", Time: "03:00"}
	miss := 5 * time.Minute

	// lastRun yesterday 03:00; now is today 03:01 -> due, on time (not missed).
	lastRun := time.Date(2026, 6, 29, 3, 0, 0, 0, time.UTC)
	now := time.Date(2026, 6, 30, 3, 1, 0, 0, time.UTC)
	fire, at, missed := scheduleDue(sc, lastRun, now, miss)
	if !fire || missed {
		t.Fatalf("on-time daily: fire=%v missed=%v at=%v", fire, missed, at)
	}

	// App was down: now is today 09:00, well past the 03:00 window -> catch-up.
	now = time.Date(2026, 6, 30, 9, 0, 0, 0, time.UTC)
	fire, _, missed = scheduleDue(sc, lastRun, now, miss)
	if !fire || !missed {
		t.Fatalf("missed window should be a catch-up: fire=%v missed=%v", fire, missed)
	}

	// Not yet due: now is before the next scheduled time.
	now = time.Date(2026, 6, 29, 23, 0, 0, 0, time.UTC)
	if fire, _, _ := scheduleDue(sc, lastRun, now, miss); fire {
		t.Fatal("should not fire before the next scheduled time")
	}

	// Unschedulable (bad custom cron) never fires.
	if fire, _, _ := scheduleDue(Schedule{Kind: "custom", Cron: "not a cron"}, lastRun, now, miss); fire {
		t.Fatal("invalid schedule must not fire")
	}
}

// TestPrunePlan locks in the scheduled-prune decision (F17): a disabled schedule
// never prunes and never moves the baseline; the first evaluation establishes a
// baseline (no immediate backfill); a passed window fires; an unschedulable
// schedule never fires.
func TestPrunePlan(t *testing.T) {
	now := time.Date(2026, 6, 30, 9, 0, 0, 0, time.UTC)
	daily := Schedule{Enabled: true, Kind: "daily", Time: "03:00"}

	// Disabled: never fires, baseline untouched — even with a long-stale lastRun.
	stale := now.Add(-72 * time.Hour)
	off := daily
	off.Enabled = false
	if fire, nl := prunePlan(off, stale, now); fire || !nl.Equal(stale) {
		t.Fatalf("disabled must not prune or move baseline: fire=%v newLast=%v", fire, nl)
	}

	// First evaluation (zero lastRun): establish a baseline at now, do NOT fire.
	if fire, nl := prunePlan(daily, time.Time{}, now); fire || !nl.Equal(now) {
		t.Fatalf("first eval should set baseline=now without firing: fire=%v newLast=%v", fire, nl)
	}

	// Window passed since the last sweep: fire and advance the baseline to now.
	lastRun := time.Date(2026, 6, 29, 3, 0, 0, 0, time.UTC) // 03:00 yesterday
	if fire, nl := prunePlan(daily, lastRun, now); !fire || !nl.Equal(now) {
		t.Fatalf("due window should fire and advance baseline: fire=%v newLast=%v", fire, nl)
	}

	// Not yet due: keep the baseline, don't fire.
	soon := time.Date(2026, 6, 30, 3, 1, 0, 0, time.UTC) // just after this run's last fire
	future := time.Date(2026, 6, 30, 12, 0, 0, 0, time.UTC)
	if fire, nl := prunePlan(daily, soon, future); fire || !nl.Equal(soon) {
		t.Fatalf("before next window: fire=%v newLast=%v", fire, nl)
	}

	// Unschedulable (bad custom cron) never fires and never moves the baseline.
	bad := Schedule{Enabled: true, Kind: "custom", Cron: "not a cron"}
	if fire, nl := prunePlan(bad, stale, now); fire || !nl.Equal(stale) {
		t.Fatalf("invalid prune schedule must not fire: fire=%v newLast=%v", fire, nl)
	}
}

// TestScheduleRowRoundTrip verifies the friendly schedule survives the store's
// row form (name, kind, time, targets, enabled) and gets a valid computed cron.
func TestScheduleRowRoundTrip(t *testing.T) {
	sc := Schedule{
		Name: "DBs hourly", Enabled: true, Kind: "weekly", Time: "02:30", Weekday: 3,
		Targets: []ScheduleTarget{{NodeID: "n1", ContainerName: "pg"}}, IncludeStopped: true,
	}
	row, err := sc.toRow()
	if err != nil {
		t.Fatalf("toRow: %v", err)
	}
	if row.Cron != "30 2 * * 3" {
		t.Fatalf("computed cron = %q, want %q", row.Cron, "30 2 * * 3")
	}
	if !row.Enabled {
		t.Fatal("enabled column must mirror the schedule")
	}
	got := scheduleFromRow(row)
	if got.Name != sc.Name || got.Kind != sc.Kind || got.Time != sc.Time || got.Weekday != sc.Weekday {
		t.Fatalf("round-trip mismatch: %+v", got)
	}
	if !got.IncludeStopped || len(got.Targets) != 1 || got.Targets[0].ContainerName != "pg" {
		t.Fatalf("targets/include-stopped lost: %+v", got)
	}

	// A custom schedule with an invalid cron is rejected up front.
	if _, err := (Schedule{Kind: "custom", Cron: "nope"}).toRow(); err == nil {
		t.Fatal("invalid custom cron must be rejected by toRow")
	}
}

// TestScheduleStackTarget covers F47: a stack target round-trips through storage
// (old-JSON compatibility) and the target-validation rules.
func TestScheduleStackTarget(t *testing.T) {
	// Round-trip a consistent stack target.
	sc := Schedule{
		Name: "myapp nightly", Enabled: true, Kind: "daily", Time: "03:00",
		Targets: []ScheduleTarget{{NodeID: "n1", Stack: "myapp", Consistent: true}},
	}
	row, err := sc.toRow()
	if err != nil {
		t.Fatalf("toRow: %v", err)
	}
	got := scheduleFromRow(row)
	if len(got.Targets) != 1 || got.Targets[0].Stack != "myapp" || !got.Targets[0].Consistent {
		t.Fatalf("stack target lost in round-trip: %+v", got.Targets)
	}

	// Legacy container JSON (no stack/consistent keys) must unmarshal with zero values.
	var legacy Schedule
	if err := json.Unmarshal([]byte(`{"targets":[{"node_id":"n1","container_name":"pg"}]}`), &legacy); err != nil {
		t.Fatalf("legacy unmarshal: %v", err)
	}
	if legacy.Targets[0].Stack != "" || legacy.Targets[0].Consistent {
		t.Fatalf("legacy target must have empty stack/consistent: %+v", legacy.Targets[0])
	}

	// Validation: a target can't be both a stack and a container.
	both := Schedule{Kind: "daily", Time: "03:00", Targets: []ScheduleTarget{{NodeID: "n1", Stack: "myapp", ContainerName: "pg"}}}
	if _, err := both.toRow(); err == nil {
		t.Fatal("a target set to both a stack and a container must be rejected")
	}
	// Validation: consistent only with a stack.
	consNoStack := Schedule{Kind: "daily", Time: "03:00", Targets: []ScheduleTarget{{NodeID: "n1", ContainerName: "pg", Consistent: true}}}
	if _, err := consNoStack.toRow(); err == nil {
		t.Fatal("app-consistent without a stack must be rejected")
	}
}

// TestSchedulePerDestination covers F27: a schedule can override its offsite
// destinations, an override to an empty list means local-only, a schedule without
// the override uses the effective policy, and the fields round-trip through storage.
func TestSchedulePerDestination(t *testing.T) {
	eff := []string{"offsiteA", "offsiteB"}

	// No override → effective policy destinations unchanged.
	if got := scheduleDests(Schedule{}, eff); len(got) != 2 || got[0] != "offsiteA" || got[1] != "offsiteB" {
		t.Fatalf("no override should use effective: %v", got)
	}
	// Override to a specific offsite set.
	if got := scheduleDests(Schedule{DestinationsExplicit: true, Destinations: []string{"onlyA"}}, eff); len(got) != 1 || got[0] != "onlyA" {
		t.Fatalf("override should use the schedule's set: %v", got)
	}
	// Override to an empty list = local-only (no offsite).
	if got := scheduleDests(Schedule{DestinationsExplicit: true, Destinations: []string{}}, eff); len(got) != 0 {
		t.Fatalf("empty override should be local-only: %v", got)
	}

	// The enqueued options carry EXACTLY the schedule's destinations, kept explicit.
	s := &Server{store: testStore(t)}
	over := Schedule{DestinationsExplicit: true, Destinations: []string{"onlyA"}}
	o := s.scheduledBackupOptions("n1", "cid1", "", scheduleDests(over, eff))
	if !o.DestinationsExplicit || len(o.Destinations) != 1 || o.Destinations[0] != "onlyA" {
		t.Fatalf("options must carry the schedule's exact destinations, explicit: %+v", o)
	}
	// Local-only override → explicit + empty.
	oLocal := s.scheduledBackupOptions("n1", "cid1", "", scheduleDests(Schedule{DestinationsExplicit: true, Destinations: []string{}}, eff))
	if !oLocal.DestinationsExplicit || len(oLocal.Destinations) != 0 {
		t.Fatalf("local-only must be explicit + empty: %+v", oLocal)
	}

	// GET /api/schedules round-trips the fields (persisted in OptionsJSON).
	sc := Schedule{
		Name: "Weekly offsite", Enabled: true, Kind: "weekly", Time: "03:00", Weekday: 0,
		DestinationsExplicit: true, Destinations: []string{"offsiteA"},
	}
	row, err := sc.toRow()
	if err != nil {
		t.Fatalf("toRow: %v", err)
	}
	back := scheduleFromRow(row)
	if !back.DestinationsExplicit || len(back.Destinations) != 1 || back.Destinations[0] != "offsiteA" {
		t.Fatalf("destinations lost on round-trip: %+v", back)
	}
	// A legacy schedule (no override) round-trips as not-explicit.
	if back2 := scheduleFromRow(mustRow(t, Schedule{Name: "n", Kind: "daily", Time: "02:00"})); back2.DestinationsExplicit {
		t.Fatalf("legacy schedule must not be destination-explicit: %+v", back2)
	}
}

func mustRow(t *testing.T, sc Schedule) *store.Schedule {
	t.Helper()
	row, err := sc.toRow()
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// TestNamedSchedulesIndependent persists two schedules and confirms they are
// evaluated independently: at one instant one is due (and a catch-up) while the
// other is not yet due / on-time, driven purely by their own last_run baselines.
func TestNamedSchedulesIndependent(t *testing.T) {
	st := testStore(t)

	nightly := Schedule{Name: "Nightly 02:00", Enabled: true, Kind: "daily", Time: "02:00",
		Targets: []ScheduleTarget{{NodeID: "n1"}}}
	late := Schedule{Name: "Nightly 04:00", Enabled: true, Kind: "daily", Time: "04:00",
		Targets: []ScheduleTarget{{NodeID: "n2"}}}
	for i, sc := range []Schedule{nightly, late} {
		row, err := sc.toRow()
		if err != nil {
			t.Fatal(err)
		}
		row.ID = "sched" + strconv.Itoa(i)
		if err := st.UpsertSchedule(row); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := st.ListSchedules()
	if err != nil || len(rows) != 2 {
		t.Fatalf("expected 2 schedule rows, got %d (err=%v)", len(rows), err)
	}

	miss := 5 * time.Minute

	// Independent firing: at 02:01 the 02:00 schedule is due, the 04:00 one isn't.
	now := time.Date(2026, 6, 30, 2, 1, 0, 0, time.UTC)
	aLast := time.Date(2026, 6, 29, 2, 0, 0, 0, time.UTC)
	bLast := time.Date(2026, 6, 29, 4, 0, 0, 0, time.UTC)
	if fire, _, _ := scheduleDue(nightly, aLast, now, miss); !fire {
		t.Fatal("02:00 schedule should be due at 02:01")
	}
	if fire, _, _ := scheduleDue(late, bLast, now, miss); fire {
		t.Fatal("04:00 schedule must NOT be due at 02:01 (independent)")
	}

	// Independent catch-up: at 04:01, the 02:00 schedule (baseline 2 days ago) is a
	// missed-window catch-up, while the 04:00 schedule (baseline today 03:00) fires
	// on time — neither influences the other.
	now = time.Date(2026, 6, 30, 4, 1, 0, 0, time.UTC)
	aStale := time.Date(2026, 6, 28, 2, 0, 0, 0, time.UTC)
	bFresh := time.Date(2026, 6, 30, 3, 0, 0, 0, time.UTC)
	if fire, _, missed := scheduleDue(nightly, aStale, now, miss); !fire || !missed {
		t.Fatalf("stale 02:00 schedule should be a catch-up: fire=%v missed=%v", fire, missed)
	}
	if fire, _, missed := scheduleDue(late, bFresh, now, miss); !fire || missed {
		t.Fatalf("fresh 04:00 schedule should fire on time: fire=%v missed=%v", fire, missed)
	}
}

// TestMigrateSchedules seeds the legacy single-schedule setting and confirms the
// startup migration creates one "Default" schedule carrying its baseline, and is
// idempotent (a second run doesn't duplicate it).
func TestMigrateSchedules(t *testing.T) {
	st := testStore(t)
	s := &Server{store: st}

	// No legacy setting → nothing migrated.
	s.migrateSchedules()
	if rows, _ := st.ListSchedules(); len(rows) != 0 {
		t.Fatalf("expected no schedules without a legacy setting, got %d", len(rows))
	}

	legacy := Schedule{Enabled: true, Kind: "weekly", Time: "03:00", Weekday: 0,
		Targets: []ScheduleTarget{{NodeID: "n1", ContainerName: "web"}}}
	lj, _ := json.Marshal(legacy)
	if err := st.SetSetting("schedule", string(lj)); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting("schedule.last_run", "1750000000"); err != nil {
		t.Fatal(err)
	}

	s.migrateSchedules()
	rows, _ := st.ListSchedules()
	if len(rows) != 1 {
		t.Fatalf("expected 1 migrated schedule, got %d", len(rows))
	}
	got := scheduleFromRow(rows[0])
	if got.Name != "Default" {
		t.Fatalf("migrated schedule name = %q, want Default", got.Name)
	}
	if rows[0].LastRun != 1750000000 {
		t.Fatalf("migrated last_run = %d, want the legacy baseline", rows[0].LastRun)
	}
	if len(got.Targets) != 1 || got.Targets[0].ContainerName != "web" {
		t.Fatalf("migrated targets lost: %+v", got.Targets)
	}

	// Idempotent: a second migration doesn't duplicate (table no longer empty).
	s.migrateSchedules()
	if rows, _ := st.ListSchedules(); len(rows) != 1 {
		t.Fatalf("migration must be idempotent, got %d schedules", len(rows))
	}
}

// A container's page names the schedules that back it up, so it must match the
// scheduler: a stack target covers only its own project, a whole-server target
// only running containers unless it includes stopped ones, and within one
// schedule the most specific target is the one named.
func TestScheduleCoversFollowsTheScheduler(t *testing.T) {
	web := &dockercli.Container{ID: "c1", Name: "web", Stack: "shop", State: "running"}
	idle := &dockercli.Container{ID: "c2", Name: "idle", State: "exited"}
	wholeServer := ScheduleTarget{NodeID: "n1"}
	cases := []struct {
		name string
		sc   Schedule
		c    *dockercli.Container
		want string
	}{
		{"by name", Schedule{Targets: []ScheduleTarget{{NodeID: "n1", ContainerName: "web"}}}, web, coveredByName},
		{"by a legacy id", Schedule{Targets: []ScheduleTarget{{NodeID: "n1", ContainerID: "c1"}}}, web, coveredByName},
		{"through its stack", Schedule{Targets: []ScheduleTarget{{NodeID: "n1", Stack: "shop"}}}, web, coveredByStack},
		{"another stack", Schedule{Targets: []ScheduleTarget{{NodeID: "n1", Stack: "blog"}}}, web, ""},
		{"the whole server", Schedule{Targets: []ScheduleTarget{wholeServer}}, web, coveredByNode},
		{"another server", Schedule{Targets: []ScheduleTarget{{NodeID: "n2"}}}, web, ""},
		{"stopped, left out", Schedule{Targets: []ScheduleTarget{wholeServer}}, idle, ""},
		{"stopped, included", Schedule{IncludeStopped: true, Targets: []ScheduleTarget{wholeServer}}, idle, coveredByNode},
		{"the most specific target", Schedule{Targets: []ScheduleTarget{wholeServer, {NodeID: "n1", Stack: "shop"}, {NodeID: "n1", ContainerName: "web"}}}, web, coveredByName},
	}
	for _, tc := range cases {
		if got := scheduleCovers(tc.sc, "n1", tc.c, nil); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The schedule set for a container is shown even when it is switched off, so
// the page can say it exists and is not running.
func TestContainerSchedulesIncludeSwitchedOffOnes(t *testing.T) {
	web := &dockercli.Container{ID: "c1", Name: "web", Stack: "shop", State: "running"}
	s := &Server{store: testStore(t), stats: map[string]*nodeStat{"n1": {Containers: []*dockercli.Container{web}}}}
	for _, sc := range []Schedule{
		{ID: "off", Name: "Weekly offsite", Kind: "weekly", Time: "04:00", Targets: []ScheduleTarget{{NodeID: "n1", Stack: "shop"}}},
		{ID: "other", Name: "Blog nightly", Enabled: true, Kind: "daily", Time: "03:00", Targets: []ScheduleTarget{{NodeID: "n1", Stack: "blog"}}},
	} {
		row, err := sc.toRow()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.store.UpsertSchedule(row); err != nil {
			t.Fatal(err)
		}
	}

	got := s.containerSchedules("n1", "c1", "web")
	if len(got) != 1 || got[0].ID != "off" || got[0].Enabled || got[0].Covers != coveredByStack {
		t.Fatalf("want only the switched-off stack schedule, got %+v", got)
	}
}

// Taking one stack out of a schedule took more with it: a stack target has empty
// container fields, and the match ignored the stack, so it also matched the
// node's whole-server target and every other stack on it. The missing-stack
// auto-clean removes targets exactly this way.
func TestRemovingAStackTargetLeavesTheOthers(t *testing.T) {
	s := &Server{store: testStore(t)}
	sc := Schedule{ID: "nightly", Name: "Nightly", Enabled: true, Kind: "daily", Time: "03:00", Targets: []ScheduleTarget{
		{NodeID: "n1"}, {NodeID: "n1", Stack: "shop", Consistent: true}, {NodeID: "n1", Stack: "blog"},
	}}
	row, err := sc.toRow()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpsertSchedule(row); err != nil {
		t.Fatal(err)
	}

	s.removeScheduleTargets("nightly", []ScheduleTarget{{NodeID: "n1", Stack: "shop"}})

	got, err := s.store.GetSchedule("nightly")
	if err != nil {
		t.Fatal(err)
	}
	left := scheduleFromRow(got).Targets
	if len(left) != 2 || left[0].Stack != "" || left[1].Stack != "blog" {
		t.Fatalf("only the shop stack should be gone, left %+v", left)
	}
}

// A stack's page names what backs it up: the stack itself, some of its
// services by name, or the whole server — and says which schedule is its own.
func TestStackCoverageFollowsTheScheduler(t *testing.T) {
	web := &dockercli.Container{ID: "c1", Name: "shop-web-1", Stack: "shop", State: "running"}
	db := &dockercli.Container{ID: "c2", Name: "shop-db-1", Stack: "shop", State: "running"}
	members := []*dockercli.Container{web, db}
	cases := []struct {
		name       string
		sc         Schedule
		covers     string
		consistent bool
		services   int
	}{
		{"the stack, app-consistent", Schedule{Targets: []ScheduleTarget{{NodeID: "n1", Stack: "shop", Consistent: true}}}, coveredByStack, true, 0},
		{"one service by name", Schedule{Targets: []ScheduleTarget{{NodeID: "n1", ContainerName: "shop-db-1"}}}, coveredByName, false, 1},
		{"the whole server", Schedule{Targets: []ScheduleTarget{{NodeID: "n1"}}}, coveredByNode, false, 0},
		{"the stack beats the server", Schedule{Targets: []ScheduleTarget{{NodeID: "n1"}, {NodeID: "n1", Stack: "shop"}}}, coveredByStack, false, 0},
		{"another stack", Schedule{Targets: []ScheduleTarget{{NodeID: "n1", Stack: "blog"}}}, "", false, 0},
		{"another server", Schedule{Targets: []ScheduleTarget{{NodeID: "n2", Stack: "shop"}}}, "", false, 0},
	}
	for _, tc := range cases {
		got, covered := stackCoverage(tc.sc, "n1", "shop", members, nil)
		if covered != (tc.covers != "") || got.Covers != tc.covers || got.Consistent != tc.consistent || len(got.Services) != tc.services {
			t.Errorf("%s: got %+v (covered %v)", tc.name, got, covered)
		}
	}
}

// A stack gets its own schedule from its page, edits it in place, can be taken
// out of a shared schedule without touching that schedule's other targets, and
// removing its own schedule deletes it.
func TestStackOwnSchedule(t *testing.T) {
	s := &Server{store: testStore(t), stats: map[string]*nodeStat{}}
	if err := s.store.UpsertNode(&store.Node{ID: "n1", Name: "node-a"}); err != nil {
		t.Fatal(err)
	}
	shared := Schedule{ID: "nightly", Name: "Nightly", Enabled: true, Kind: "daily", Time: "03:00", Targets: []ScheduleTarget{
		{NodeID: "n1", Stack: "shop", Consistent: true}, {NodeID: "n1", ContainerName: "other"},
	}}
	row, err := shared.toRow()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpsertSchedule(row); err != nil {
		t.Fatal(err)
	}

	weekly := `{"enabled":true,"kind":"weekly","time":"04:00","weekday":3,"monthday":1,"cron":"","consistent":true}`
	got := callStackSchedule(t, s, http.MethodPut, "", weekly)
	own := ownEntry(got)
	if len(got) != 2 || own == nil || own.Name != "shop on node-a" || !own.Consistent || own.Kind != "weekly" || len(own.Targets) != 1 {
		t.Fatalf("want the shared schedule plus the stack's own, got %+v", got)
	}

	ownRow, _ := s.store.GetSchedule(own.ID)
	ownRow.LastRun = 12345
	if err := s.store.UpsertSchedule(ownRow); err != nil {
		t.Fatal(err)
	}
	got = callStackSchedule(t, s, http.MethodPut, "", strings.Replace(weekly, "04:00", "05:30", 1))
	if edited := ownEntry(got); len(got) != 2 || edited == nil || edited.ID != own.ID || edited.Time != "05:30" || edited.LastRun != 12345 {
		t.Fatalf("an edit changes the same schedule and keeps its baseline, got %+v", got)
	}

	got = callStackSchedule(t, s, http.MethodDelete, "nightly", "")
	nightly, _ := s.store.GetSchedule("nightly")
	if len(got) != 1 || len(scheduleFromRow(nightly).Targets) != 1 || scheduleFromRow(nightly).Targets[0].ContainerName != "other" {
		t.Fatalf("taking the stack out of a shared schedule keeps its other targets, got %+v", scheduleFromRow(nightly).Targets)
	}

	got = callStackSchedule(t, s, http.MethodDelete, own.ID, "")
	if _, err := s.store.GetSchedule(own.ID); err == nil || len(got) != 0 {
		t.Fatalf("removing the stack from its own schedule deletes it, left %+v", got)
	}

	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodDelete, "/", nil)
	r.SetPathValue("id", "n1")
	r.SetPathValue("project", "shop")
	r.SetPathValue("sid", "nightly")
	s.handleRemoveStackFromSchedule(rec, r)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("a schedule the stack is not in = %d, want 404", rec.Code)
	}
}

// callStackSchedule calls the stack schedule endpoints for stack "shop" on n1:
// PUT sets its own schedule, DELETE takes it out of schedule sid.
func callStackSchedule(t *testing.T, s *Server, method, sid, body string) []stackSchedule {
	t.Helper()
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(method, "/", strings.NewReader(body))
	r.SetPathValue("id", "n1")
	r.SetPathValue("project", "shop")
	r.SetPathValue("sid", sid)
	if method == http.MethodPut {
		s.handleSetStackSchedule(rec, r)
	} else {
		s.handleRemoveStackFromSchedule(rec, r)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("%s = %d: %s", method, rec.Code, rec.Body.String())
	}
	var out []stackSchedule
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func ownEntry(list []stackSchedule) *stackSchedule {
	for i := range list {
		if list[i].Own {
			return &list[i]
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// DBC-011: a window that has fired owes a backup of each of its targets until the
// target has been taken on. These drive the scheduler the way the running server
// does — a tick, a stop, another start on the same catalog — against fake Docker
// daemons, so they say the same thing about the scheduler as it was before.
// ---------------------------------------------------------------------------

const (
	scheduleTestID       = "nightly"
	scheduleTestStack    = "shop"
	scheduleNodeOne      = "n1"
	scheduleNodeTwo      = "n2"
	fakeDockerAPIVersion = "1.44"
	containerListPath    = "/containers/json"
	composeProjectLabel  = "com.docker.compose.project"
	// A window this old is past scheduleMissThreshold; onTimeWindowAge is not.
	missedWindowAge = 2 * time.Hour
	onTimeWindowAge = time.Minute
	// baselineSlack puts a baseline between two daily windows, clear of both.
	baselineSlack = time.Hour
	// startsAtOnce is how many starts tick at the same moment.
	startsAtOnce        = 8
	snapshotStartedLine = "Starting app-consistent snapshot of the stack"
	missedWindowLayout  = "2006-01-02 15:04"
)

// How a fake node answers its first container list.
const (
	answersAtOnce  = false
	holdsFirstList = true
)

type listedContainer struct{ id, name, state, stack string }

var (
	webContainer   = listedContainer{id: "web-id", name: "web", state: "running"}
	idleContainer  = listedContainer{id: "idle-id", name: "idle", state: "exited"}
	dbContainer    = listedContainer{id: "db-id", name: "db", state: "running"}
	shopWebService = listedContainer{id: "shop-web-id", name: "shop-web-1", state: "running", stack: scheduleTestStack}
)

func containerListJSON(t *testing.T, containers []listedContainer) []byte {
	t.Helper()
	listed := []map[string]any{}
	for _, c := range containers {
		entry := map[string]any{"Id": c.id, "Names": []string{"/" + c.name}, "State": c.state, "Labels": map[string]string{}}
		if c.stack != "" {
			entry["Labels"] = map[string]string{composeProjectLabel: c.stack}
		}
		listed = append(listed, entry)
	}
	encoded, err := json.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// scheduleNode is a fake Docker daemon that answers container lists. Its first
// list can be held: a node that is slow to answer, and, for the start that asked,
// the moment DockBack died.
type scheduleNode struct {
	address string
	lists   atomic.Int32
	asked   chan struct{}
	hold    chan struct{}
	letGo   sync.Once
}

func (node *scheduleNode) answer() {
	node.letGo.Do(func() { close(node.hold) })
}

func (node *scheduleNode) serve(listing []byte, holdFirstList bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", fakeDockerAPIVersion)
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, containerListPath) {
			return
		}
		if node.lists.Add(1) == 1 && holdFirstList {
			node.asked <- struct{}{}
			select {
			case <-node.hold:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = w.Write(listing)
	}
}

// scheduleFleet is one catalog and its nodes, which DockBack is started on as
// often as a test needs: every start is a new process as far as the catalog knows.
type scheduleFleet struct {
	t     *testing.T
	store *store.Store
	nodes map[string]*scheduleNode
}

func newScheduleFleet(t *testing.T) *scheduleFleet {
	t.Helper()
	return &scheduleFleet{t: t, store: testStore(t), nodes: map[string]*scheduleNode{}}
}

func (f *scheduleFleet) addNode(id string, holdFirstList bool, containers ...listedContainer) *scheduleNode {
	f.t.Helper()
	node := &scheduleNode{asked: make(chan struct{}, 1), hold: make(chan struct{})}
	daemon := httptest.NewServer(node.serve(containerListJSON(f.t, containers), holdFirstList))
	f.t.Cleanup(func() {
		node.answer()
		daemon.Close()
	})
	node.address = "tcp://" + daemon.Listener.Addr().String()
	if err := f.store.UpsertNode(&store.Node{ID: id, Name: "node-" + id}); err != nil {
		f.t.Fatal(err)
	}
	f.nodes[id] = node
	return node
}

// start is DockBack starting on the catalog. Its engine knows no node, so an
// app-consistent snapshot that is let run ends at once.
func (f *scheduleFleet) start() *Server {
	f.t.Helper()
	nodes := dockercli.NewRegistry()
	for id, node := range f.nodes {
		nodes.Set(dockercli.NodeConn{ID: id, Transport: dockercli.TransportTCPProxy, Address: node.address})
	}
	s := &Server{
		store:    f.store,
		cfg:      &config.Config{},
		reg:      nodes,
		locks:    newOpLocks(),
		stats:    map[string]*nodeStat{},
		jobs:     map[string]*backupJob{},
		queueSig: make(chan struct{}, 1),
		engine:   &backup.Engine{Store: f.store, Reg: dockercli.NewRegistry(), Log: func(string, string, string) {}},
	}
	f.t.Cleanup(func() { _ = drain(s, drainLimit) })
	return s
}

// startDuringARotation is a start whose master key is being rotated, so an
// app-consistent snapshot it starts stays under way for as long as a test needs.
func (f *scheduleFleet) startDuringARotation() *Server {
	f.t.Helper()
	s := f.start()
	release, held := s.holdBackupsForRotation()
	if !held {
		f.t.Fatal("the rotation should hold backups")
	}
	f.t.Cleanup(release)
	return s
}

// saveDueSchedule saves a daily schedule whose latest window opened about
// windowAge ago, with a baseline that leaves that many windows unaccounted for.
// It returns the oldest of them, which is the one a tick accounts for.
func (f *scheduleFleet) saveDueSchedule(windowAge time.Duration, windowsOwed int, targets ...ScheduleTarget) time.Time {
	f.t.Helper()
	latest := time.Now().Add(-windowAge).Truncate(time.Minute)
	schedule := Schedule{ID: scheduleTestID, Name: "Nightly", Enabled: true, Kind: "daily", Time: latest.Format("15:04"), Targets: targets}
	row, err := schedule.toRow()
	if err != nil {
		f.t.Fatal(err)
	}
	row.LastRun = latest.AddDate(0, 0, -windowsOwed).Add(baselineSlack).Unix()
	if err := f.store.UpsertSchedule(row); err != nil {
		f.t.Fatal(err)
	}
	return latest.AddDate(0, 0, 1-windowsOwed)
}

func (f *scheduleFleet) lastRun() int64 {
	f.t.Helper()
	row, err := f.store.GetSchedule(scheduleTestID)
	if err != nil {
		f.t.Fatal(err)
	}
	return row.LastRun
}

// queuedContainers is the container of every job in the catalog's queue.
func (f *scheduleFleet) queuedContainers() []string {
	f.t.Helper()
	rows, err := f.store.ListQueuedJobs()
	if err != nil {
		f.t.Fatal(err)
	}
	containers := []string{}
	for _, row := range rows {
		var options backup.Options
		if err := json.Unmarshal([]byte(row.OptsJSON), &options); err != nil {
			f.t.Fatal(err)
		}
		containers = append(containers, options.ContainerID)
	}
	slices.Sort(containers)
	return containers
}

func (f *scheduleFleet) mustHaveQueued(why string, want ...string) {
	f.t.Helper()
	if queued := f.queuedContainers(); !slices.Equal(queued, want) {
		f.t.Fatalf("%s: the queue holds %v, want %v", why, queued, want)
	}
}

func (f *scheduleFleet) missedWindowAlerts() []*store.Alert {
	f.t.Helper()
	alerts, err := f.store.ListAlerts(false, 50, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	missed := []*store.Alert{}
	for _, alert := range alerts {
		if alert.Kind == notify.KindMissedSchedule {
			missed = append(missed, alert)
		}
	}
	return missed
}

func (f *scheduleFleet) snapshotsStarted() int {
	f.t.Helper()
	lines, err := f.store.GetRunLog("stack:" + scheduleTestStack)
	if err != nil {
		f.t.Fatal(err)
	}
	started := 0
	for _, line := range lines {
		if strings.Contains(line.Msg, snapshotStartedLine) {
			started++
		}
	}
	return started
}

// tickUntilHeld runs one scheduler tick on a start whose node holds its first
// container list, and returns once the tick is waiting there. The channel closes
// when the tick has returned.
func (f *scheduleFleet) tickUntilHeld(s *Server, node *scheduleNode) <-chan struct{} {
	f.t.Helper()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		s.schedulerTick()
	}()
	f.t.Cleanup(func() {
		node.answer()
		<-returned
	})
	select {
	case <-node.asked:
	case <-returned:
		f.t.Fatal("the tick returned without asking the node for its containers")
	case <-time.After(settleLimit):
		f.t.Fatal("the tick never asked the node for its containers")
	}
	return returned
}

func snapshotUnderWay(s *Server) bool {
	key := stackKey(scheduleNodeOne, scheduleTestStack, "")
	if !s.locks.acquireRestore(key) {
		return true
	}
	s.locks.releaseRestore(key)
	return false
}

// The interruption the finding names. The window is accounted for, DockBack dies
// while it is still asking the node what to back up, and nothing says a backup is
// owed: the next start found a fresh baseline and queued nothing.
func TestAWindowThatFiredBeforeDockBackDiedIsHandedOutAtTheNextStart(t *testing.T) {
	f := newScheduleFleet(t)
	node := f.addNode(scheduleNodeOne, holdsFirstList, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne})
	baseline := f.lastRun()

	died := f.tickUntilHeld(f.start(), node)

	if f.lastRun() == baseline {
		t.Fatal("the window should be accounted for by the time its targets are looked up")
	}
	f.mustHaveQueued("nothing is queued while the node has not answered")

	restarted := f.start()
	restarted.schedulerTick()
	restarted.schedulerTick()

	f.mustHaveQueued("the next start hands out what the window owed, once", webContainer.id)

	node.answer()
	<-died
	f.mustHaveQueued("a start that was only slow does not hand it out a second time", webContainer.id)
}

// Partial fan-out: one node's backups were queued and the next node had not
// answered. The next start finishes the window and repeats nothing.
func TestAWindowHandedOutInPartIsFinishedWithoutRepeatingWhatWasQueued(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	slow := f.addNode(scheduleNodeTwo, holdsFirstList, dbContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne}, ScheduleTarget{NodeID: scheduleNodeTwo})

	f.tickUntilHeld(f.start(), slow)
	f.mustHaveQueued("the first node's backup is queued before the second node answers", webContainer.id)

	restarted := f.start()
	restarted.resumeQueuedJobs()
	restarted.schedulerTick()

	f.mustHaveQueued("the next start queues the rest of the window and repeats nothing", dbContainer.id, webContainer.id)
	if depth := restarted.queueDepth(); depth != 2 {
		t.Fatalf("the next start has %d job(s) to run, want both", depth)
	}
}

// Duplicate startup: however many starts look at a due window at the same moment,
// it is accounted for and handed out once.
func TestStartsTickingAtOnceHandAWindowOutOnce(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne})
	together := make(chan struct{})
	var ticked sync.WaitGroup
	for range startsAtOnce {
		s := f.start()
		ticked.Go(func() {
			<-together
			s.schedulerTick()
		})
	}

	close(together)
	ticked.Wait()

	f.mustHaveQueued("one window is one backup of the container", webContainer.id)
}

// An app-consistent snapshot runs outside the queue, so nothing durable said it
// was owed. One that a crash or a stop cut short was simply gone.
func TestAnAppConsistentSnapshotCutShortIsRunAgainAtTheNextStart(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, shopWebService)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne, Stack: scheduleTestStack, Consistent: true})

	died := f.startDuringARotation()
	died.schedulerTick()
	if !snapshotUnderWay(died) {
		t.Fatal("the window's snapshot should be under way")
	}

	restarted := f.startDuringARotation()
	restarted.schedulerTick()
	if !snapshotUnderWay(restarted) {
		t.Fatal("a snapshot that never finished must be started again by the next start")
	}
	restarted.schedulerTick()
	if started := f.snapshotsStarted(); started != 2 {
		t.Fatalf("a snapshot that is under way must not be started again: %d starts, want one by each start", started)
	}

	if err := drain(restarted, drainLimit); err != nil {
		t.Fatal(err)
	}
	afterTheStop := f.startDuringARotation()
	afterTheStop.schedulerTick()
	if !snapshotUnderWay(afterTheStop) {
		t.Fatal("a snapshot DockBack stopped under must be started again by the next start")
	}
}

// The other side: a snapshot that ran to its end, whatever the end was, is over.
func TestAnAppConsistentSnapshotThatRanIsNotRunAgain(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, shopWebService)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne, Stack: scheduleTestStack, Consistent: true})

	s := f.start()
	s.schedulerTick()
	waitUntil(t, "the snapshot to end", func() bool { return !snapshotUnderWay(s) })
	s.schedulerTick()
	f.start().schedulerTick()

	if started := f.snapshotsStarted(); started != 1 {
		t.Fatalf("the snapshot was started %d times, want once", started)
	}
}

// The normal path: a window on time is one backup of what its target takes, the
// baseline moves, and nobody is told a window was missed.
func TestAWindowOnTimeIsHandedOutOnce(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer, idleContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne})
	baseline := f.lastRun()

	s := f.start()
	s.schedulerTick()
	s.schedulerTick()

	f.mustHaveQueued("a whole-server target takes the running container", webContainer.id)
	if depth := s.queueDepth(); depth != 1 {
		t.Fatalf("the start has %d job(s) to run, want one", depth)
	}
	if f.lastRun() <= baseline {
		t.Fatal("the window must be accounted for")
	}
	if missed := f.missedWindowAlerts(); len(missed) != 0 {
		t.Fatalf("a window on time is not a missed one: %+v", missed[0])
	}
}

// Missed windows: however many were missed, one run catches up, and the alert
// names the oldest of them, in the server's own time zone.
func TestMissedWindowsAreCaughtUpByOneRun(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	oldest := f.saveDueSchedule(missedWindowAge, 3, ScheduleTarget{NodeID: scheduleNodeOne})

	s := f.start()
	s.schedulerTick()
	s.schedulerTick()

	f.mustHaveQueued("three missed windows are one catch-up backup", webContainer.id)
	missed := f.missedWindowAlerts()
	if len(missed) != 1 {
		t.Fatalf("one catch-up is one alert, got %d", len(missed))
	}
	if when := oldest.Format(missedWindowLayout); !strings.Contains(missed[0].Message, when) {
		t.Fatalf("the alert should name the window at %s: %q", when, missed[0].Message)
	}
}

// Once DockBack is stopping, a window is left for the next start: accounting for
// it now would leave its targets to a process that is going away.
func TestNoWindowIsAccountedForOnceDockBackIsStopping(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne})
	baseline := f.lastRun()
	stopping := f.start()
	if err := drain(stopping, drainLimit); err != nil {
		t.Fatal(err)
	}

	stopping.schedulerTick()

	if f.lastRun() != baseline {
		t.Fatal("a start that is stopping must leave the window to the next start")
	}
	f.mustHaveQueued("a start that is stopping queues nothing")
	f.start().schedulerTick()
	f.mustHaveQueued("the next start accounts for the window and hands it out", webContainer.id)
}

// A stop while a node is slow to answer: the stop does not wait out the node,
// nothing is queued after it, and the target is still owed.
func TestAStopWhileANodeIsSlowLeavesItsTargetOwed(t *testing.T) {
	f := newScheduleFleet(t)
	node := f.addNode(scheduleNodeOne, holdsFirstList, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1, ScheduleTarget{NodeID: scheduleNodeOne})
	stopped := f.start()
	ticking := f.tickUntilHeld(stopped, node)

	mustHaveDrained(t, drainInBackground(stopped))
	node.answer()
	<-ticking

	f.mustHaveQueued("nothing is queued once the stop has returned")
	f.start().schedulerTick()
	f.mustHaveQueued("the next start hands out what the stopped one still owed", webContainer.id)
}

// A schedule's time of day is read in the zone of its baseline, which in the
// running server is the server's own. The same two instants in another zone are a
// different window.
func TestScheduleDueFollowsTheZoneOfItsBaseline(t *testing.T) {
	eastOfUTC := time.FixedZone("UTC+3", 3*60*60)
	daily := Schedule{Enabled: true, Kind: "daily", Time: "03:00"}
	baseline := time.Date(2026, 6, 29, 3, 0, 0, 0, eastOfUTC)
	now := time.Date(2026, 6, 30, 3, 1, 0, 0, eastOfUTC)

	fire, window, missed := scheduleDue(daily, baseline, now, scheduleMissThreshold)

	if !fire || missed || !window.Equal(time.Date(2026, 6, 30, 3, 0, 0, 0, eastOfUTC)) {
		t.Fatalf("03:00 in the baseline's zone: fire=%v missed=%v window=%v", fire, missed, window)
	}
	_, inUTC, missedInUTC := scheduleDue(daily, baseline.UTC(), now.UTC(), scheduleMissThreshold)
	if !inUTC.Equal(time.Date(2026, 6, 29, 3, 0, 0, 0, time.UTC)) || !missedInUTC {
		t.Fatalf("the same instants read in UTC are the 03:00 UTC window, long missed: window=%v missed=%v", inUTC, missedInUTC)
	}
}

// ---------------------------------------------------------------------------
// What each kind of target takes. DBC-011 changes none of it, and it is held here
// because the fan-out was taken apart to hand targets out one at a time.
// ---------------------------------------------------------------------------

const (
	scheduleByHandName    = "By hand"
	scheduleRunAction     = "schedule.run"
	targetRemovedAction   = "schedule.target.autoremoved"
	goneContainerName     = "gone"
	offsiteForTheSchedule = "offsite-a"
	daysOfGrace           = 1
	missingForDays        = 2
	recentlyBackedUpHours = 24
)

var (
	shopDBService  = listedContainer{id: "shop-db-id", name: "shop-db-1", state: "running", stack: scheduleTestStack}
	spareContainer = listedContainer{id: "spare-id", name: "spare", state: "exited"}
)

func (f *scheduleFleet) queuedOptions() []backup.Options {
	f.t.Helper()
	rows, err := f.store.ListQueuedJobs()
	if err != nil {
		f.t.Fatal(err)
	}
	queued := []backup.Options{}
	for _, row := range rows {
		var options backup.Options
		if err := json.Unmarshal([]byte(row.OptsJSON), &options); err != nil {
			f.t.Fatal(err)
		}
		queued = append(queued, options)
	}
	return queued
}

func (f *scheduleFleet) audited(action, target, detail string) bool {
	f.t.Helper()
	entries, err := f.store.ListAudit(1000)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Action == action && entry.Target == target && entry.Detail == detail {
			return true
		}
	}
	return false
}

func (f *scheduleFleet) savedTargets() []ScheduleTarget {
	f.t.Helper()
	row, err := f.store.GetSchedule(scheduleTestID)
	if err != nil {
		f.t.Fatal(err)
	}
	return scheduleFromRow(row).Targets
}

func (f *scheduleFleet) missingSince(label string) string {
	f.t.Helper()
	since, err := f.store.GetSetting(scheduleMissingKey(scheduleNodeOne, label), "")
	if err != nil {
		f.t.Fatal(err)
	}
	return since
}

func (f *scheduleFleet) setMissingSince(label string, since time.Time) {
	f.t.Helper()
	if err := f.store.SetSetting(scheduleMissingKey(scheduleNodeOne, label), strconv.FormatInt(since.Unix(), 10)); err != nil {
		f.t.Fatal(err)
	}
}

func TestARunAskedForByHandQueuesWhatEachKindOfTargetTakes(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer, idleContainer, shopWebService, shopDBService)
	f.addNode(scheduleNodeTwo, answersAtOnce, dbContainer, spareContainer)
	s := f.start()

	s.runScheduleTargets(Schedule{
		Name: scheduleByHandName, IncludeStopped: true,
		DestinationsExplicit: true, Destinations: []string{offsiteForTheSchedule},
		Targets: []ScheduleTarget{
			{NodeID: scheduleNodeOne, ContainerName: idleContainer.name},
			{NodeID: scheduleNodeOne, ContainerID: webContainer.id},
			{NodeID: scheduleNodeOne, Stack: scheduleTestStack},
			{NodeID: scheduleNodeTwo},
		},
	})

	f.mustHaveQueued("a name whatever its state, a legacy id, every member of a stack, and a whole server with its stopped containers",
		dbContainer.id, idleContainer.id, shopDBService.id, shopWebService.id, spareContainer.id, webContainer.id)
	for _, options := range f.queuedOptions() {
		if !options.DestinationsExplicit || !slices.Equal(options.Destinations, []string{offsiteForTheSchedule}) {
			t.Errorf("%s must go where its schedule sends it: %+v", options.ContainerID, options.Destinations)
		}
	}
	if !f.audited(scheduleRunAction, scheduleByHandName, "6 containers") {
		t.Error("the run is audited with how many containers it started")
	}
	if depth := s.queueDepth(); depth != 6 {
		t.Errorf("the dispatcher has %d job(s), want 6", depth)
	}
}

// F13: a target that is not on its node is skipped and alerted on, and once it has
// been missing for the grace period it is taken out of the saved schedule. One
// that is back loses its marker.
func TestAScheduleTargetThatIsGoneIsSkippedThenTakenOutOfTheSchedule(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer)
	f.saveDueSchedule(onTimeWindowAge, 1,
		ScheduleTarget{NodeID: scheduleNodeOne, ContainerName: goneContainerName},
		ScheduleTarget{NodeID: scheduleNodeOne, Stack: scheduleTestStack},
		ScheduleTarget{NodeID: scheduleNodeOne, ContainerName: webContainer.name},
	)
	if err := f.store.SetSetting(autocleanMissingDaysKey, strconv.Itoa(daysOfGrace)); err != nil {
		t.Fatal(err)
	}
	stackLabel := "stack:" + scheduleTestStack
	f.setMissingSince(webContainer.name, time.Now())
	s := f.start()
	saved, err := f.store.GetSchedule(scheduleTestID)
	if err != nil {
		t.Fatal(err)
	}

	s.runScheduleTargets(scheduleFromRow(saved))

	f.mustHaveQueued("only the target that is there is backed up", webContainer.id)
	if f.missingSince(goneContainerName) == "" || f.missingSince(stackLabel) == "" {
		t.Error("a target that is gone is remembered from its first miss")
	}
	if f.missingSince(webContainer.name) != "" {
		t.Error("a target that is back loses its marker")
	}
	if left := f.savedTargets(); len(left) != 3 {
		t.Fatalf("within the grace period the schedule keeps its targets, left %+v", left)
	}
	for _, label := range []string{goneContainerName, stackLabel} {
		alert, err := f.store.LastAlertForDedup(alertDedup(notify.KindTargetMissing, scheduleNodeOne+"/"+label))
		if err != nil || alert == nil {
			t.Errorf("%s: a missing target raises an alert (%v)", label, err)
		}
	}

	longAgo := time.Now().AddDate(0, 0, -missingForDays)
	f.setMissingSince(goneContainerName, longAgo)
	f.setMissingSince(stackLabel, longAgo)
	s.runScheduleTargets(scheduleFromRow(saved))

	left := f.savedTargets()
	if len(left) != 1 || left[0].ContainerName != webContainer.name {
		t.Fatalf("past the grace period the missing targets are taken out, left %+v", left)
	}
	for _, label := range []string{goneContainerName, stackLabel} {
		if f.missingSince(label) != "" {
			t.Errorf("%s: a removed target leaves no marker", label)
		}
		if !f.audited(targetRemovedAction, scheduleNodeOne+"/"+label, `schedule="Nightly" missing_days=1`) {
			t.Errorf("%s: taking a target out is audited", label)
		}
	}
}

// PLAN §4.2: a container with a minimum interval is left out of a run that comes
// before the interval is over, whether it was named or reached through its stack.
func TestAContainerBackedUpTooRecentlyIsLeftOutOfARun(t *testing.T) {
	f := newScheduleFleet(t)
	f.addNode(scheduleNodeOne, answersAtOnce, webContainer, shopWebService, shopDBService)
	for _, recent := range []listedContainer{webContainer, shopWebService} {
		throttle := store.PolicyOverride{OverrideFrequency: true, MinIntervalHours: recentlyBackedUpHours}
		if err := f.store.SetPolicyOverride(store.ContainerScope(scheduleNodeOne, recent.name), throttle); err != nil {
			t.Fatal(err)
		}
		seedBackup(t, f.store, "earlier-"+recent.id, scheduleNodeOne, recent.stack, recent.name, time.Now().Unix(), backup.Manifest{})
	}

	f.start().runScheduleTargets(Schedule{Name: scheduleByHandName, Targets: []ScheduleTarget{
		{NodeID: scheduleNodeOne, ContainerName: webContainer.name},
		{NodeID: scheduleNodeOne, Stack: scheduleTestStack},
	}})

	f.mustHaveQueued("only the container whose interval is over is backed up", shopDBService.id)
}
