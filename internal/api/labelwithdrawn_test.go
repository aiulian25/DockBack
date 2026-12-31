package api

import (
	"database/sql"
	"path/filepath"
	"testing"

	"dockback/internal/backup"
	"dockback/internal/config"
	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// The guide promises that deleting one dockback.* label undoes exactly what that
// label had set. These refresh a container's labels step by step against a real
// catalog and read the stored policy back after each step.

const (
	labelNode      = "n1"
	labelContainer = "photos"
	labelMedia     = "/media"
	labelConfig    = "/config"
)

type labelFixture struct {
	server *Server
	path   string
}

func labelServer(t *testing.T) labelFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "catalog.db")
	return labelFixture{server: labelServerAt(t, path), path: path}
}

func labelServerAt(t *testing.T, path string) *Server {
	t.Helper()
	catalog, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { catalog.Close() })
	key := make([]byte, 32)
	registry := dockercli.NewRegistry()
	return &Server{
		store: catalog, cfg: &config.Config{EncryptionKey: key}, locks: newOpLocks(),
		stats: map[string]*nodeStat{}, jobs: map[string]*backupJob{}, reg: registry,
		queueSig: make(chan struct{}, 1), bcast: newBroadcaster(64),
		engine: &backup.Engine{Store: catalog, Reg: registry, Key: key, Log: func(string, string, string) {}},
	}
}

// refresh is one inventory refresh that lists the container with these labels.
func (f labelFixture) refresh(labels map[string]string) {
	container := &dockercli.Container{
		ID: "cid-photos", Name: labelContainer, Labels: labels,
		Mounts: []dockercli.Mount{
			{Type: "bind", Source: "/srv/config", Destination: labelConfig, RW: true},
			{Type: "bind", Source: "/srv/media", Destination: labelMedia, RW: true},
		},
	}
	f.server.stats[labelNode] = &nodeStat{Containers: []*dockercli.Container{container}}
	f.server.applyLabelPolicies(labelNode, []*dockercli.Container{container})
}

func (f labelFixture) pauseMode() string {
	mode, _ := f.server.store.GetSetting(backup.PauseModeKey(labelNode, labelContainer), "")
	return mode
}

func (f labelFixture) retentionOverridden() bool {
	override, _ := f.server.store.GetPolicyOverride(store.ContainerScope(labelNode, labelContainer))
	return override.OverrideRetention
}

func (f labelFixture) hasMountSelection() bool {
	_, chosen := f.server.engine.MountSelection(labelNode, labelContainer)
	return chosen
}

func (f labelFixture) schedulesHolding(t *testing.T) []string {
	t.Helper()
	rows, err := f.server.store.ListSchedules()
	if err != nil {
		t.Fatal(err)
	}
	var holding []string
	for _, row := range rows {
		for _, target := range scheduleFromRow(row).Targets {
			if target.NodeID == labelNode && target.ContainerName == labelContainer {
				holding = append(holding, row.ID)
			}
		}
	}
	return holding
}

func (f labelFixture) addSchedule(t *testing.T, id string) {
	t.Helper()
	row, err := Schedule{ID: id, Name: id, Enabled: true, Kind: "daily", Time: "03:00"}.toRow()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.server.store.UpsertSchedule(row); err != nil {
		t.Fatal(err)
	}
}

var everyLabel = map[string]string{
	"dockback.enable":         "true",
	"dockback.pause-mode":     "stop",
	"dockback.retention":      "daily:7,weekly:4",
	"dockback.mounts.exclude": labelMedia,
}

func without(labels map[string]string, removed string) map[string]string {
	kept := map[string]string{}
	for key, value := range labels {
		if key != removed {
			kept[key] = value
		}
	}
	return kept
}

func TestRemovingOneLabelRevertsThatSettingOnly(t *testing.T) {
	fixture := labelServer(t)
	fixture.refresh(everyLabel)
	if fixture.pauseMode() != backup.PauseStop || !fixture.retentionOverridden() || !fixture.hasMountSelection() || len(fixture.schedulesHolding(t)) != 1 {
		t.Fatalf("the labels were not applied: pause=%q retention=%v mounts=%v schedules=%v",
			fixture.pauseMode(), fixture.retentionOverridden(), fixture.hasMountSelection(), fixture.schedulesHolding(t))
	}

	fixture.refresh(without(everyLabel, "dockback.pause-mode"))

	if mode := fixture.pauseMode(); mode != "" {
		t.Fatalf("the pause mode label was removed and the container still stops for backups: %q", mode)
	}
	if !fixture.retentionOverridden() || !fixture.hasMountSelection() || len(fixture.schedulesHolding(t)) != 1 {
		t.Fatal("removing one label must leave what the other labels set")
	}
}

func TestEachWithdrawnLabelReturnsToItsInheritedValue(t *testing.T) {
	cases := []struct {
		label    string
		reverted func(labelFixture, *testing.T) bool
	}{
		{"dockback.pause-mode", func(f labelFixture, _ *testing.T) bool { return f.pauseMode() == "" }},
		{"dockback.retention", func(f labelFixture, _ *testing.T) bool { return !f.retentionOverridden() }},
		{"dockback.mounts.exclude", func(f labelFixture, _ *testing.T) bool { return !f.hasMountSelection() }},
		{"dockback.enable", func(f labelFixture, t *testing.T) bool { return len(f.schedulesHolding(t)) == 0 }},
	}
	for _, c := range cases {
		t.Run(c.label, func(t *testing.T) {
			fixture := labelServer(t)
			fixture.refresh(everyLabel)

			fixture.refresh(without(everyLabel, c.label))

			if !c.reverted(fixture, t) {
				t.Fatalf("removing %s left its setting in place", c.label)
			}
		})
	}
}

// The audit's sequence: two labels, one removed, then the other. After the
// middle refresh the marker no longer mentioned the pause mode, so the last
// refresh could not undo it.
func TestPartialThenCompleteRemovalLeavesNothingBehind(t *testing.T) {
	fixture := labelServer(t)
	both := map[string]string{"dockback.enable": "true", "dockback.pause-mode": "stop"}

	fixture.refresh(both)
	fixture.refresh(without(both, "dockback.pause-mode"))
	fixture.refresh(map[string]string{})

	if mode := fixture.pauseMode(); mode != "" {
		t.Fatalf("no label is left and the container still stops for backups: %q", mode)
	}
	if holding := fixture.schedulesHolding(t); len(holding) != 0 {
		t.Fatalf("no label is left and the container is still scheduled by %v", holding)
	}
	if marker, _ := fixture.server.store.GetSetting(labelMarkerKey(labelNode, labelContainer), ""); marker != "" {
		t.Fatalf("a marker is left: %s", marker)
	}
}

func TestRepeatedRefreshesChangeNothing(t *testing.T) {
	fixture := labelServer(t)
	remaining := without(everyLabel, "dockback.pause-mode")
	fixture.refresh(everyLabel)
	fixture.refresh(remaining)
	// A value set by hand once the label no longer owns the field.
	if err := fixture.server.store.SetSetting(backup.PauseModeKey(labelNode, labelContainer), backup.PausePause); err != nil {
		t.Fatal(err)
	}

	fixture.refresh(remaining)
	fixture.refresh(remaining)

	if mode := fixture.pauseMode(); mode != backup.PausePause {
		t.Fatalf("a later refresh overwrote a value set by hand: %q", mode)
	}
}

func TestAManualValueTheLabelsNeverSetIsKept(t *testing.T) {
	fixture := labelServer(t)
	if err := fixture.server.store.SetSetting(backup.PauseModeKey(labelNode, labelContainer), backup.PausePause); err != nil {
		t.Fatal(err)
	}
	onlyEnable := map[string]string{"dockback.enable": "true", "dockback.retention": "daily:7"}

	fixture.refresh(onlyEnable)
	fixture.refresh(without(onlyEnable, "dockback.retention"))
	fixture.refresh(map[string]string{})

	if mode := fixture.pauseMode(); mode != backup.PausePause {
		t.Fatalf("a pause mode the labels never set was changed to %q", mode)
	}
}

func TestChangingTheNamedScheduleMovesTheContainer(t *testing.T) {
	fixture := labelServer(t)
	fixture.addSchedule(t, "nightly")
	fixture.addSchedule(t, "weekly")

	fixture.refresh(map[string]string{"dockback.enable": "true", "dockback.schedule": "nightly"})
	fixture.refresh(map[string]string{"dockback.enable": "true", "dockback.schedule": "weekly"})

	if holding := fixture.schedulesHolding(t); len(holding) != 1 || holding[0] != "weekly" {
		t.Fatalf("want the container in weekly only, it is in %v", holding)
	}
}

func TestTheRevertedValuesSurviveAReopen(t *testing.T) {
	fixture := labelServer(t)
	fixture.refresh(everyLabel)
	fixture.refresh(without(everyLabel, "dockback.pause-mode"))
	fixture.server.store.Close()

	reopened := labelFixture{server: labelServerAt(t, fixture.path), path: fixture.path}

	if mode := reopened.pauseMode(); mode != "" {
		t.Fatalf("after a restart the container stops for backups again: %q", mode)
	}
	if !reopened.retentionOverridden() {
		t.Fatal("after a restart the retention the remaining label sets is gone")
	}
	reopened.refresh(without(everyLabel, "dockback.pause-mode"))
	if mode := reopened.pauseMode(); mode != "" {
		t.Fatalf("the first refresh after a restart put the pause mode back: %q", mode)
	}
}

// A write the catalog refuses is tried again at the next refresh: the marker is
// what says "already applied", so it is not written until the rest was.
func TestAFailedRevertIsRetriedAtTheNextRefresh(t *testing.T) {
	fixture := labelServer(t)
	fixture.refresh(everyLabel)
	second, err := sql.Open("sqlite", fixture.path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	pauseKey := backup.PauseModeKey(labelNode, labelContainer)
	if _, err := second.Exec(`CREATE TRIGGER refuse_pause_delete BEFORE DELETE ON settings WHEN OLD.key = '` + pauseKey + `' BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}

	fixture.refresh(without(everyLabel, "dockback.pause-mode"))
	if fixture.pauseMode() != backup.PauseStop {
		t.Fatal("the fixture should have refused the delete")
	}
	if _, err := second.Exec(`DROP TRIGGER refuse_pause_delete`); err != nil {
		t.Fatal(err)
	}
	fixture.refresh(without(everyLabel, "dockback.pause-mode"))

	if mode := fixture.pauseMode(); mode != "" {
		t.Fatalf("the revert was not tried again: %q", mode)
	}
}

func TestWithdrawnLabelPolicyNamesOnlyWhatWasGivenUp(t *testing.T) {
	enabled := true
	before := dockbackPolicy{Enable: &enabled, PauseMode: backup.PauseStop, ExcludeMounts: []string{labelMedia}, Retention: &store.PolicyOverride{KeepDaily: 7}}

	kept := withdrawnLabelPolicy(before, before)
	if kept.Enable != nil || kept.PauseMode != "" || kept.ExcludeMounts != nil || kept.Retention != nil {
		t.Fatalf("nothing was withdrawn: %+v", kept)
	}
	changed := withdrawnLabelPolicy(before, dockbackPolicy{Enable: &enabled, PauseMode: backup.PausePause})
	if changed.PauseMode != "" || changed.Retention == nil || len(changed.ExcludeMounts) != 1 || changed.Enable != nil {
		t.Fatalf("a changed value is not a withdrawn one: %+v", changed)
	}
}

// A mount exclusion the catalog refuses to store is tried again at the next
// refresh, like the other label-owned settings.
func TestAFailedMountExclusionIsRetriedAtTheNextRefresh(t *testing.T) {
	fixture := labelServer(t)
	second, err := sql.Open("sqlite", fixture.path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	mountsKey := backup.MountSelectionKey(labelNode, labelContainer)
	if _, err := second.Exec(`CREATE TRIGGER refuse_mount_insert BEFORE INSERT ON settings WHEN NEW.key = '` + mountsKey + `' BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	onlyExclude := map[string]string{"dockback.mounts.exclude": labelMedia}

	fixture.refresh(onlyExclude)
	if fixture.hasMountSelection() {
		t.Fatal("the fixture should have refused the write")
	}
	if marker, _ := fixture.server.store.GetSetting(labelMarkerKey(labelNode, labelContainer), ""); marker != "" {
		t.Fatalf("the labels were recorded as applied although the exclusion was not stored: %s", marker)
	}
	if _, err := second.Exec(`DROP TRIGGER refuse_mount_insert`); err != nil {
		t.Fatal(err)
	}
	fixture.refresh(onlyExclude)

	if !fixture.hasMountSelection() {
		t.Fatal("the exclusion was not tried again")
	}
}
