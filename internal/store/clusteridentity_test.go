package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// FIX-062: a cluster has one identity for its members and for its policy.

const (
	policyThirtyGenerations = `{"override_retention":true,"generations":30,"destinations":["d1"],"override_destinations":true}`
	policyThreeGenerations  = `{"override_retention":true,"generations":3,"destinations":[]}`
)

// legacyCatalog is a catalog as an older version left it: nodes spelled as they
// were typed, with no registry to make them agree, and whatever policy rows
// those spellings were saved under.
func legacyCatalog(t *testing.T, nodeClusters map[string]string, policies map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "legacy.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`DELETE FROM clusters`); err != nil {
		t.Fatal(err)
	}
	for id, cluster := range nodeClusters {
		if _, err := raw.Exec(`INSERT INTO nodes(id, name, transport, address, cluster, created_at) VALUES(?,?,?,?,?,?)`,
			id, id, "local", "", cluster, 1); err != nil {
			t.Fatal(err)
		}
	}
	for scope, override := range policies {
		if _, err := raw.Exec(`INSERT INTO policy_overrides(scope, json) VALUES(?,?)`, scope, override); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func reopened(t *testing.T, path string) *Store {
	t.Helper()
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestEveryMemberOfAnUpgradedClusterResolvesToItsPolicy(t *testing.T) {
	path := legacyCatalog(t, map[string]string{"n1": "Prod", "n2": "prod"}, nil)

	for opening := 1; opening <= 2; opening++ {
		st := reopened(t, path)
		clusters, err := st.ListClusters()
		if err != nil {
			t.Fatal(err)
		}
		if len(clusters) != 1 || clusters[0].Nodes != 2 {
			t.Fatalf("opening %d: one cluster of two members, got %+v", opening, clusters)
		}
		if opening == 1 {
			if err := st.SetPolicyOverride(ClusterScope(clusters[0].Name), PolicyOverride{OverrideRetention: true, Generations: 30}); err != nil {
				t.Fatal(err)
			}
		}
		for _, node := range []string{"n1", "n2"} {
			scope := st.NodeClusterScope(node)
			if scope != ClusterScope(clusters[0].Name) {
				t.Errorf("opening %d: %s resolves to %q, want the cluster's own scope %q", opening, node, scope, ClusterScope(clusters[0].Name))
			}
			if policy, found := st.GetPolicyOverride(scope); !found || policy.Generations != 30 {
				t.Errorf("opening %d: %s does not get the cluster's policy: %+v found=%v", opening, node, policy, found)
			}
		}
		st.Close()
	}
}

func TestOneCaseRuleCoversNamesOutsideASCII(t *testing.T) {
	st := tStore(t)
	first, err := st.EnsureCluster("Équipe")
	if err != nil {
		t.Fatal(err)
	}
	if second, err := st.EnsureCluster("équipe"); err != nil || second != first {
		t.Fatalf("another spelling must resolve to the registered one: %q err=%v", second, err)
	}
	if err := st.CreateCluster("ÉQUIPE", "", ""); err == nil {
		t.Error("a third spelling must not be a new cluster")
	}
	if got, err := st.GetCluster("ÉQUIPE"); err != nil || got.Name != first {
		t.Errorf("any spelling finds the cluster: %+v err=%v", got, err)
	}
	if err := st.CreateCluster("Staging", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.RenameCluster("staging", "équipe"); err == nil {
		t.Error("a rename onto another spelling of an existing cluster must be refused")
	}
	if err := st.RenameCluster("ÉQUIPE", "équipe"); err != nil {
		t.Errorf("re-casing a cluster is allowed: %v", err)
	}
}

func TestClustersThatDifferOnlyByCaseAreMergedWithTheirMembers(t *testing.T) {
	path := legacyCatalog(t, map[string]string{"n1": "Équipe", "n2": "équipe", "n3": "other"}, nil)

	st := reopened(t, path)
	clusters, err := st.ListClusters()
	if err != nil {
		t.Fatal(err)
	}
	members := map[string]int{}
	for _, cluster := range clusters {
		members[cluster.Name] = cluster.Nodes
	}
	if len(clusters) != 2 || members["other"] != 1 {
		t.Fatalf("two clusters, the merged one and the other: %+v", members)
	}
	if st.NodeCluster("n1") != st.NodeCluster("n2") {
		t.Errorf("both members belong to one cluster: %q and %q", st.NodeCluster("n1"), st.NodeCluster("n2"))
	}
}

func TestAPolicyUnderAnotherSpellingIsMovedWhenItIsTheOnlyOne(t *testing.T) {
	path := legacyCatalog(t, map[string]string{"n1": "Prod", "n2": "prod"},
		map[string]string{"cluster:prod": policyThirtyGenerations, "cluster:PROD": policyThirtyGenerations})

	st := reopened(t, path)
	registered := st.NodeCluster("n1")
	if policy, found := st.GetPolicyOverride(ClusterScope(registered)); !found || policy.Generations != 30 {
		t.Fatalf("the cluster's policy must be under its registered name: %+v found=%v", policy, found)
	}
	if conflicts := st.ClusterPolicyConflicts(); len(conflicts) != 0 {
		t.Errorf("two rows that say the same thing are no conflict: %v", conflicts)
	}
	var rows int
	raw, _ := sql.Open("sqlite", path)
	defer raw.Close()
	_ = raw.QueryRow(`SELECT COUNT(*) FROM policy_overrides WHERE scope LIKE 'cluster:%'`).Scan(&rows)
	if rows != 1 {
		t.Errorf("one policy row for the cluster, got %d", rows)
	}
	var backups int
	_ = raw.QueryRow(`SELECT COUNT(*) FROM settings WHERE key LIKE 'clusters.identity_backup.%'`).Scan(&backups)
	if backups != 1 {
		t.Errorf("a copy of what was changed must be kept, got %d", backups)
	}
}

func TestConflictingPoliciesAreReportedAndNeitherIsLost(t *testing.T) {
	path := legacyCatalog(t, map[string]string{"n1": "Prod", "n2": "prod"}, nil)
	first := reopened(t, path)
	registered := first.NodeCluster("n1")
	first.Close()
	other := "cluster:PROD"
	if ClusterScope(registered) == other {
		other = "cluster:pROD"
	}
	raw, _ := sql.Open("sqlite", path)
	for scope, override := range map[string]string{ClusterScope(registered): policyThirtyGenerations, other: policyThreeGenerations} {
		if _, err := raw.Exec(`INSERT INTO policy_overrides(scope, json) VALUES(?,?)`, scope, override); err != nil {
			t.Fatal(err)
		}
	}
	raw.Close()

	st := reopened(t, path)
	for _, node := range []string{"n1", "n2"} {
		if policy, _ := st.GetPolicyOverride(st.NodeClusterScope(node)); policy.Generations != 30 {
			t.Errorf("%s must get the policy under the registered name: %+v", node, policy)
		}
	}
	cluster, err := st.GetCluster(registered)
	if err != nil || len(cluster.PolicyConflict) != 1 || cluster.PolicyConflict[0] != other {
		t.Fatalf("the cluster must be marked with the unused policy: %+v err=%v", cluster, err)
	}
	if _, kept := st.GetPolicyOverride(other); !kept {
		t.Error("the unused policy must stay until the operator decides")
	}

	if err := st.SettleClusterPolicyConflict(registered); err != nil {
		t.Fatal(err)
	}
	if settled, _ := st.GetCluster(registered); len(settled.PolicyConflict) != 0 {
		t.Errorf("a settled cluster is no longer marked: %+v", settled)
	}
	if _, kept := st.GetPolicyOverride(other); kept {
		t.Error("the unused policy is removed once the operator has decided")
	}
}

func TestACatalogThatAlreadyAgreesIsLeftAlone(t *testing.T) {
	path := legacyCatalog(t, map[string]string{"n1": "prod", "n2": "prod"}, map[string]string{"cluster:prod": policyThirtyGenerations})
	reopened(t, path).Close()
	reopened(t, path).Close()

	raw, _ := sql.Open("sqlite", path)
	defer raw.Close()
	var backups int
	_ = raw.QueryRow(`SELECT COUNT(*) FROM settings WHERE key LIKE 'clusters.identity_backup.%'`).Scan(&backups)
	if backups != 0 {
		t.Errorf("nothing was changed, so no rollback copy is written: %d", backups)
	}
}
