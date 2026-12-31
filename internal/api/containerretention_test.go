package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"dockback/internal/backup"
	"dockback/internal/store"
)

// A retention rule set on one container alone, with every wider control at
// zero. The preview resolved the rule per container and offered a prune; the
// prune button and the scheduled sweep looked only at the global and per-server
// rules, found none, and did nothing.

const containerRuleKeeps = 1

// noWiderRule sets every global control to zero, the automatic-snapshot budget
// included, which is otherwise three.
func noWiderRule(t *testing.T, s *Server) {
	t.Helper()
	for _, key := range []string{retentionGenerationsKey, retentionDailyKey, retentionWeeklyKey, retentionMonthlyKey, retentionYearlyKey, "retention.autosnap_keep"} {
		if err := s.store.SetSetting(key, "0"); err != nil {
			t.Fatal(err)
		}
	}
}

func containerRule(t *testing.T, s *Server, target string) {
	t.Helper()
	rule := store.PolicyOverride{OverrideRetention: true, Generations: containerRuleKeeps}
	if err := s.store.SetPolicyOverride(store.ContainerScope("n1", target), rule); err != nil {
		t.Fatal(err)
	}
}

// backupOf stores a verified full backup of a container; a bigger age is older.
func backupOf(t *testing.T, s *Server, target, id string, age int) {
	t.Helper()
	manifest, err := json.Marshal(backup.Manifest{BackupID: id, TargetName: target})
	if err != nil {
		t.Fatal(err)
	}
	row := &store.Backup{ID: id, NodeID: "n1", TargetName: target, Status: "success", Verified: "verified",
		CreatedAt: time.Now().AddDate(0, 0, -age).Unix(), ManifestJSON: string(manifest), StorageKey: "k/" + id}
	if err := s.store.CreateBackup(row); err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpdateBackup(row); err != nil {
		t.Fatal(err)
	}
}

func stillListed(s *Server, id string) bool {
	_, err := s.store.GetBackup(id)
	return err == nil
}

// containerRuleFixture: "app" has the rule and two backups, "other" has no rule
// and two backups.
func containerRuleFixture(t *testing.T) *Server {
	t.Helper()
	s := previewServer(t)
	noWiderRule(t, s)
	containerRule(t, s, "app")
	backupOf(t, s, "app", "app-old", 2)
	backupOf(t, s, "app", "app-new", 1)
	backupOf(t, s, "other", "other-old", 2)
	backupOf(t, s, "other", "other-new", 1)
	return s
}

func onlyTheRuledContainersOlderBackupIsGone(t *testing.T, s *Server) {
	t.Helper()
	if stillListed(s, "app-old") {
		t.Error("the older backup of the container with the rule was not pruned")
	}
	for _, id := range []string{"app-new", "other-old", "other-new"} {
		if !stillListed(s, id) {
			t.Errorf("%s was pruned; no rule asks for that", id)
		}
	}
}

func TestAPruneThePreviewOffersForAContainerRuleIsCarriedOut(t *testing.T) {
	s := containerRuleFixture(t)
	previewed := retentionPreview(t, s)
	if previewed["app-old"].Action != "prune" || previewed["app-new"].Action != "keep" || previewed["other-old"].Action != "keep" {
		t.Fatalf("the preview: %+v", previewed)
	}

	rec := prune(s, "")

	if rec.Code != http.StatusOK {
		t.Fatalf("the prune the preview offered was refused: %d %s", rec.Code, rec.Body.String())
	}
	var done struct {
		Pruned int `json:"pruned"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &done); err != nil || done.Pruned != 1 {
		t.Fatalf("pruned %d, want 1: %s", done.Pruned, rec.Body.String())
	}
	onlyTheRuledContainersOlderBackupIsGone(t, s)
}

// makeThePruneDue saves a daily prune schedule whose window passed since it last ran.
func makeThePruneDue(t *testing.T, s *Server) {
	t.Helper()
	schedule, _ := json.Marshal(Schedule{Enabled: true, Kind: "daily", Time: time.Now().Add(-time.Minute).Format("15:04")})
	if err := s.store.SetSetting(retentionPruneScheduleKey, string(schedule)); err != nil {
		t.Fatal(err)
	}
	lastRan := time.Now().Add(-2 * time.Hour).Unix()
	if err := s.store.SetSetting(retentionPruneLastRunKey, strconv.FormatInt(lastRan, 10)); err != nil {
		t.Fatal(err)
	}
}

func waitForScheduledPrune(t *testing.T, s *Server) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if ran, _ := s.store.AuditHas("retention.prune.scheduled"); ran {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the scheduled prune did not run")
}

func TestADueScheduledPruneAppliesAContainerRule(t *testing.T) {
	s := containerRuleFixture(t)
	s.bcast = newBroadcaster(32)
	makeThePruneDue(t, s)

	s.retentionPruneTick()
	waitForScheduledPrune(t, s)

	onlyTheRuledContainersOlderBackupIsGone(t, s)
}

func TestAContainerRuleLeavesPinsAndHoldsAlone(t *testing.T) {
	s := containerRuleFixture(t)
	containerRule(t, s, "held")
	backupOf(t, s, "held", "held-old", 2)
	backupOf(t, s, "held", "held-new", 1)
	if err := s.store.SetSetting(backup.RetentionHoldKey("n1", "held"), "suspicious change"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.SetBackupPin("app-old", true); err != nil {
		t.Fatal(err)
	}

	if rec := prune(s, ""); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}

	for _, id := range []string{"app-old", "app-new", "held-old", "held-new", "other-old", "other-new"} {
		if !stillListed(s, id) {
			t.Errorf("%s was pruned; a pin or a hold protects it, or no rule covers it", id)
		}
	}
}

func TestWithNoRuleAnywhereNothingIsPruned(t *testing.T) {
	s := previewServer(t)
	s.bcast = newBroadcaster(32)
	noWiderRule(t, s)
	backupOf(t, s, "app", "app-old", 2)
	backupOf(t, s, "app", "app-new", 1)

	rec := prune(s, "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "no retention rule set") {
		t.Fatalf("with no rule the prune is refused as before: %d %s", rec.Code, rec.Body.String())
	}
	makeThePruneDue(t, s)
	s.retentionPruneTick()
	time.Sleep(100 * time.Millisecond)

	if ran, _ := s.store.AuditHas("retention.prune.scheduled"); ran {
		t.Fatal("a sweep ran with no rule set")
	}
	if !stillListed(s, "app-old") || !stillListed(s, "app-new") {
		t.Fatal("a backup was pruned with no rule set")
	}
}

// A rule for a container that has no backups gives a sweep nothing to judge.
func TestARuleForAContainerWithNoBackupsIsNotAReasonToSweep(t *testing.T) {
	s := previewServer(t)
	noWiderRule(t, s)
	containerRule(t, s, "never-backed-up")
	backupOf(t, s, "app", "app-old", 2)

	ruleSet, err := s.anyRetentionActive()
	if err != nil || ruleSet {
		t.Fatalf("ruleSet=%v, %v", ruleSet, err)
	}
}
