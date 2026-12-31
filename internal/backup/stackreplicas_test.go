package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

const (
	scaledProject = "shop"
	scaledNode    = "n1"
	firstReplica  = "shop-web-1"
	secondReplica = "shop-web-2"
)

// scaledStack is a project whose "web" service runs as two containers, each
// with a volume and a backup of its own, and a "db" service with one.
func scaledStack(t *testing.T) *Engine {
	t.Helper()
	e := synthEngine(t)
	containers := []struct {
		target, service string
		at              int64
	}{{firstReplica, "web", 100}, {secondReplica, "web", 101}, {"shop-db-1", "db", 102}}
	for _, container := range containers {
		man, err := json.Marshal(&Manifest{
			BackupID: container.target + "-backup", Service: container.service, Stack: scaledProject, TargetName: container.target,
			Volumes: []VolumeRef{{Destination: "/data", Type: "volume", Name: container.target + "_data"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		row := &store.Backup{ID: container.target + "-backup", NodeID: scaledNode, Stack: scaledProject, TargetName: container.target, Status: "success", CreatedAt: container.at}
		if err := e.Store.CreateBackup(row); err != nil {
			t.Fatal(err)
		}
		row.ManifestJSON, row.Verified = string(man), "verified"
		if err := e.Store.UpdateBackup(row); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func planRow(t *testing.T, plan []StackPlanEntry, service string) StackPlanEntry {
	t.Helper()
	for _, row := range plan {
		if row.Service == service {
			return row
		}
	}
	t.Fatalf("the plan has no row for %s: %+v", service, plan)
	return StackPlanEntry{}
}

// MOD-005, scaled services: a stack restore took the newest replica's backup
// for the service and said nothing about the other replica, whose volume holds
// different data.
func TestAStackPlanNamesTheReplicasItDoesNotRestore(t *testing.T) {
	e := scaledStack(t)

	plan, _, err := e.PlanStack(scaledNode, scaledProject, "")
	if err != nil {
		t.Fatal(err)
	}

	if len(plan) != 2 {
		t.Fatalf("the plan has %d rows: one per service is the contract", len(plan))
	}
	web := planRow(t, plan, "web")
	if web.TargetName != secondReplica {
		t.Errorf("the plan restores %s, not the replica with the newest backup", web.TargetName)
	}
	want := []StackReplica{{TargetName: firstReplica, BackupID: firstReplica + "-backup", CreatedAt: 100}}
	if fmt.Sprint(web.OtherReplicas) != fmt.Sprint(want) {
		t.Errorf("the replicas left out are %+v, not %+v", web.OtherReplicas, want)
	}
	if db := planRow(t, plan, "db"); len(db.OtherReplicas) != 0 {
		t.Errorf("a service with one container is said to have others: %+v", db.OtherReplicas)
	}
}

func TestAStackRestoreSaysWhichReplicasItLeavesOut(t *testing.T) {
	e := scaledStack(t)
	var logged []string
	e.Log = func(_, level, line string) { logged = append(logged, level+" "+line) }
	e.Reg = dockercli.NewRegistry()

	// The registry knows no node, so the restore ends at its first member. The
	// warning is logged before any container is touched, which is what is checked.
	_ = e.RestoreStack(context.Background(), scaledNode, scaledNode, scaledProject, StackRestoreOptions{Recreate: true})

	said := strings.Join(logged, "\n")
	if !strings.Contains(said, "WARN Service \"web\" runs as more than one container") {
		t.Fatalf("the run log does not warn about the scaled service:\n%s", said)
	}
	if !strings.Contains(said, "brings back "+secondReplica+" only") || !strings.Contains(said, firstReplica) {
		t.Errorf("the warning does not name the container restored and the one left out:\n%s", said)
	}
	if strings.Contains(said, "Service \"db\" runs as more than one container") {
		t.Errorf("a service with one container was warned about:\n%s", said)
	}
}

func TestReplicasLeftOutAreTheOtherContainersOfASelectedService(t *testing.T) {
	selected := map[string]*stackService{
		"web": {service: "web", backup: &store.Backup{ID: "b2", TargetName: secondReplica}},
	}
	containers := []store.StackContainerBackup{
		{Service: "web", TargetName: secondReplica, BackupID: "b2", CreatedAt: 101},
		{Service: "web", TargetName: firstReplica, BackupID: "b1", CreatedAt: 100},
		{Service: "cache", TargetName: "shop-cache-1", BackupID: "b3", CreatedAt: 99},
	}

	leftOut := replicasLeftOut(selected, containers)

	if len(leftOut) != 1 || len(leftOut["web"]) != 1 || leftOut["web"][0].TargetName != firstReplica {
		t.Errorf("left out: %+v", leftOut)
	}
}
