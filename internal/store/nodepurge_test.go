package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
)

// A forgotten node is removed for good once its undo window has passed. These
// check what is left in the catalog afterwards, read back from a reopened file.

const (
	goneNode    = "gone1"
	otherNode   = "other1"
	thirdNode   = "third1"
	purgeMarked = int64(1_800_000_000)
)

var fleetMaps = []string{"critical.databases", "autosnap.enabled"}

func purgeCatalog(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "catalog.db")
	catalog, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { catalog.Close() })
	for _, id := range []string{goneNode, otherNode, thirdNode} {
		if err := catalog.UpsertNode(&Node{ID: id, Name: id, Transport: "ssh", Address: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	return catalog, path
}

func closedAndReopened(t *testing.T, catalog *Store, path string) *Store {
	t.Helper()
	if err := catalog.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { again.Close() })
	return again
}

// settingsOf writes one setting of every node-keyed family for a node, and the
// same for the fleet-wide maps.
func settingsOf(t *testing.T, catalog *Store, nodeID string) []string {
	t.Helper()
	keys := []string{
		"pause:" + nodeID + ":app", "backupopts:" + nodeID + ":app", "hooks:" + nodeID + ":app", "export:" + nodeID + ":app",
		"mounts." + nodeID + ".app", "backup.ratio." + nodeID + ".app", "restore.ownership." + nodeID + ".app",
		"restore.stepup." + nodeID + ".app", "restore.health_timeout_seconds." + nodeID + ".app",
		"backup.require_write_only." + nodeID + ".app", "backup.cleanup_export." + nodeID + ".app",
		"backup.exclude_regenerable." + nodeID + ".app", "backup.bind_skip_gib." + nodeID + ".app",
		"schedule.missing_since:" + nodeID + "/app", "labelpolicy:" + nodeID + "\x00app",
		"sidecar.pin." + nodeID, "ignored:" + nodeID, "restore.folder_owner." + nodeID,
	}
	for _, key := range keys {
		if err := catalog.SetSetting(key, "x"); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

func fleetMapWith(t *testing.T, catalog *Store, setting string, nodeIDs ...string) {
	t.Helper()
	entries := map[string]bool{}
	for _, nodeID := range nodeIDs {
		entries[nodeID+"\x00app"] = true
	}
	raw, _ := json.Marshal(entries)
	if err := catalog.SetSetting(setting, string(raw)); err != nil {
		t.Fatal(err)
	}
}

func fleetMapKeys(t *testing.T, catalog *Store, setting string) map[string]bool {
	t.Helper()
	raw, _ := catalog.GetSetting(setting, "{}")
	entries := map[string]bool{}
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		t.Fatal(err)
	}
	return entries
}

func settingsPresent(catalog *Store, keys []string) []string {
	var present []string
	for _, key := range keys {
		if value, _ := catalog.GetSetting(key, ""); value != "" {
			present = append(present, key)
		}
	}
	return present
}

func forgetAndPurge(t *testing.T, catalog *Store, nodeID string) NodePurge {
	t.Helper()
	if err := catalog.SoftDeleteNode(nodeID); err != nil {
		t.Fatal(err)
	}
	purge, err := catalog.PurgeForgottenNode(nodeID, fleetMaps, purgeMarked)
	if err != nil {
		t.Fatal(err)
	}
	return purge
}

func TestAPurgedNodeLeavesNothingOfItsOwnBehind(t *testing.T) {
	catalog, path := purgeCatalog(t)
	gone := settingsOf(t, catalog, goneNode)
	kept := settingsOf(t, catalog, otherNode)
	for _, setting := range fleetMaps {
		fleetMapWith(t, catalog, setting, goneNode, otherNode)
	}
	if err := catalog.SetPolicyOverride(ContainerScope(goneNode, "app"), PolicyOverride{OverrideRetention: true, KeepDaily: 7}); err != nil {
		t.Fatal(err)
	}
	if err := catalog.SetPolicyOverride(ContainerScope(otherNode, "app"), PolicyOverride{OverrideRetention: true, KeepDaily: 7}); err != nil {
		t.Fatal(err)
	}
	_ = catalog.SaveNodeInventory(goneNode, []byte("{}"), true, "", 1)
	_ = catalog.SaveNodeInventory(otherNode, []byte("{}"), true, "", 1)
	_ = catalog.IncrNodeEvents(goneNode, "2026-12-30")
	_ = catalog.IncrNodeEvents(otherNode, "2026-12-30")

	forgetAndPurge(t, catalog, goneNode)
	after := closedAndReopened(t, catalog, path)

	if _, err := after.GetNode(goneNode); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the node row is still there: %v", err)
	}
	if left := settingsPresent(after, gone); len(left) != 0 {
		t.Fatalf("settings of the purged node survived: %q", left)
	}
	if left := settingsPresent(after, kept); len(left) != len(kept) {
		t.Fatalf("another node lost settings: %d of %d left", len(left), len(kept))
	}
	for _, setting := range fleetMaps {
		entries := fleetMapKeys(t, after, setting)
		if entries[goneNode+"\x00app"] || !entries[otherNode+"\x00app"] {
			t.Fatalf("%s after the purge: %v", setting, entries)
		}
	}
	if _, overridden := after.GetPolicyOverride(ContainerScope(goneNode, "app")); overridden {
		t.Fatal("the purged node's policy override survived")
	}
	if _, overridden := after.GetPolicyOverride(ContainerScope(otherNode, "app")); !overridden {
		t.Fatal("another node's policy override was removed")
	}
	inventories, _ := after.ListNodeInventories()
	if len(inventories) != 1 || inventories[0].NodeID != otherNode {
		t.Fatalf("inventories after the purge: %+v", inventories)
	}
	if total, _, _ := after.GetNodeEvents(goneNode, "2026-12-30"); total != 0 {
		t.Fatalf("event counts of the purged node survived: %d", total)
	}
	if total, _, _ := after.GetNodeEvents(otherNode, "2026-12-30"); total != 1 {
		t.Fatalf("another node's event counts changed: %d", total)
	}
}

func standbyOf(t *testing.T, catalog *Store, nodeID, target string) *Standby {
	t.Helper()
	standby, err := catalog.GetStandby(nodeID, target)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return standby
}

// Both roles: the purged node's own containers had standbys, and another
// server's container used the purged node as its fallback.
func TestAPurgeSettlesStandbysInBothRoles(t *testing.T) {
	catalog, path := purgeCatalog(t)
	mustSetStandby(t, catalog, goneNode, "db", otherNode)
	mustSetStandby(t, catalog, otherNode, "web", goneNode)
	mustSetStandby(t, catalog, otherNode, "cache", thirdNode)
	proven := standbyOf(t, catalog, otherNode, "web")
	if _, err := catalog.RecordStandbyResult(proven, true, 900, "booted", 1); err != nil {
		t.Fatal(err)
	}
	untouched := standbyOf(t, catalog, otherNode, "cache")
	if _, err := catalog.RecordStandbyResult(untouched, true, 700, "booted", 1); err != nil {
		t.Fatal(err)
	}

	purge := forgetAndPurge(t, catalog, goneNode)
	after := closedAndReopened(t, catalog, path)

	if purge.StandbysRemoved != 1 || standbyOf(t, after, goneNode, "db") != nil {
		t.Fatalf("the purged node's own standby must be removed: %+v", purge)
	}
	if len(purge.FallbackLost) != 1 || purge.FallbackLost[0].NodeID != otherNode || purge.FallbackLost[0].Target != "web" {
		t.Fatalf("the owner who lost a fallback was not reported: %+v", purge.FallbackLost)
	}
	lost := standbyOf(t, after, otherNode, "web")
	if lost == nil || lost.LastOK || lost.LastDetail != StandbyFallbackRemovedDetail || lost.LastRun != purgeMarked {
		t.Fatalf("a standby whose fallback is gone must be kept without proof: %+v", lost)
	}
	if lost.Assignment == proven.Assignment {
		t.Fatal("a rehearsal still running against the removed node could record over the mark")
	}
	elsewhere := standbyOf(t, after, otherNode, "cache")
	if elsewhere == nil || !elsewhere.LastOK || elsewhere.StandbyNode != thirdNode {
		t.Fatalf("a standby that never involved the purged node changed: %+v", elsewhere)
	}
}

func mustSetStandby(t *testing.T, catalog *Store, nodeID, target, fallback string) {
	t.Helper()
	if err := catalog.SetStandby(nodeID, target, fallback, 7); err != nil {
		t.Fatal(err)
	}
}

// The owner repointed their standby before the purge ran. It is theirs and valid.
func TestAPurgeLeavesAStandbyThatWasRepointedInTime(t *testing.T) {
	catalog, _ := purgeCatalog(t)
	mustSetStandby(t, catalog, otherNode, "web", goneNode)
	if err := catalog.SoftDeleteNode(goneNode); err != nil {
		t.Fatal(err)
	}
	mustSetStandby(t, catalog, otherNode, "web", thirdNode)

	purge, err := catalog.PurgeForgottenNode(goneNode, fleetMaps, purgeMarked)

	if err != nil || len(purge.FallbackLost) != 0 {
		t.Fatalf("nothing points at the purged node any more: %+v, %v", purge, err)
	}
	if repointed := standbyOf(t, catalog, otherNode, "web"); repointed == nil || repointed.StandbyNode != thirdNode || repointed.LastDetail != "" {
		t.Fatalf("the repointed standby was changed: %+v", repointed)
	}
}

func TestANodeThatWasBroughtBackIsNotPurged(t *testing.T) {
	catalog, _ := purgeCatalog(t)
	kept := settingsOf(t, catalog, goneNode)
	mustSetStandby(t, catalog, goneNode, "db", otherNode)
	if err := catalog.SoftDeleteNode(goneNode); err != nil {
		t.Fatal(err)
	}
	if err := catalog.RestoreNode(goneNode); err != nil {
		t.Fatal(err)
	}

	_, err := catalog.PurgeForgottenNode(goneNode, fleetMaps, purgeMarked)

	if !errors.Is(err, ErrNodeNotForgotten) {
		t.Fatalf("want the purge refused, got %v", err)
	}
	if _, err := catalog.GetNode(goneNode); err != nil {
		t.Fatalf("the node was removed: %v", err)
	}
	if left := settingsPresent(catalog, kept); len(left) != len(kept) || standbyOf(t, catalog, goneNode, "db") == nil {
		t.Fatal("a node that was brought back lost data")
	}
}

// A step in the middle fails: nothing at all is removed, and a later attempt
// removes everything.
func TestAFailedPurgeRemovesNothingAndCanBeRetried(t *testing.T) {
	catalog, path := purgeCatalog(t)
	gone := settingsOf(t, catalog, goneNode)
	mustSetStandby(t, catalog, goneNode, "db", otherNode)
	if err := catalog.SoftDeleteNode(goneNode); err != nil {
		t.Fatal(err)
	}
	second, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if _, err := second.Exec(`CREATE TRIGGER refuse_node_delete BEFORE DELETE ON nodes BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}

	if _, err := catalog.PurgeForgottenNode(goneNode, fleetMaps, purgeMarked); err == nil {
		t.Fatal("the fixture should have refused the node's removal")
	}
	if left := settingsPresent(catalog, gone); len(left) != len(gone) {
		t.Fatalf("a failed purge removed %d setting(s)", len(gone)-len(left))
	}
	if standbyOf(t, catalog, goneNode, "db") == nil {
		t.Fatal("a failed purge removed a standby")
	}

	if _, err := second.Exec(`DROP TRIGGER refuse_node_delete`); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.PurgeForgottenNode(goneNode, fleetMaps, purgeMarked); err != nil {
		t.Fatalf("the retry: %v", err)
	}
	if left := settingsPresent(catalog, gone); len(left) != 0 {
		t.Fatalf("after the retry: %q", left)
	}
}

// The node's row is gone already and data of its own is still lying around.
func TestLeftoversOfANodeAlreadyGoneAreRemoved(t *testing.T) {
	catalog, path := purgeCatalog(t)
	gone := settingsOf(t, catalog, "longgone")
	mustSetStandby(t, catalog, "longgone", "db", otherNode)
	mustSetStandby(t, catalog, otherNode, "web", "longgone")

	purge, err := catalog.PurgeForgottenNode("longgone", fleetMaps, purgeMarked)
	after := closedAndReopened(t, catalog, path)

	if err != nil {
		t.Fatal(err)
	}
	if left := settingsPresent(after, gone); len(left) != 0 || standbyOf(t, after, "longgone", "db") != nil {
		t.Fatalf("leftovers remain: %q", left)
	}
	if len(purge.FallbackLost) != 1 {
		t.Fatalf("the standby that pointed at it was not reported: %+v", purge.FallbackLost)
	}
}

func TestAFleetMapThatCannotBeReadStopsThePurge(t *testing.T) {
	catalog, _ := purgeCatalog(t)
	if err := catalog.SetSetting(fleetMaps[0], "not json"); err != nil {
		t.Fatal(err)
	}
	if err := catalog.SoftDeleteNode(goneNode); err != nil {
		t.Fatal(err)
	}

	if _, err := catalog.PurgeForgottenNode(goneNode, fleetMaps, purgeMarked); err == nil {
		t.Fatal("rewriting a setting that cannot be read would lose what it holds")
	}
	if _, err := catalog.GetNode(goneNode); err != nil {
		t.Fatalf("the node must still be there to retry: %v", err)
	}
}
