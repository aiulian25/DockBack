package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// One identity for a cluster (FIX-062).
//
// A cluster is named in three places: its registry row, the `cluster` column of
// each of its nodes, and the scope of its policy override. They were compared
// three ways. The registry and the member count folded ASCII case; the policy
// lookup compared the node's own spelling byte for byte; and nothing folded a
// letter outside ASCII. So a fleet upgraded with nodes spelled `Prod` and `prod`
// was one cluster of two members whose policy reached only one of them, and
// `Équipe` and `équipe` were two clusters.
//
// The identity is clusterKey: the name with every letter folded, by the Unicode
// rule, for every script. The registry row holds the spelling that is shown and
// stored everywhere else. Everything that names a cluster resolves it here.

// clusterKey is the form two spellings of one cluster share. Each rune becomes
// the smallest rune it folds with (unicode.SimpleFold), which is the rule
// strings.EqualFold applies, made into a key.
func clusterKey(name string) string {
	return strings.Map(func(r rune) rune {
		smallest := r
		for folded := unicode.SimpleFold(r); folded != r; folded = unicode.SimpleFold(folded) {
			smallest = min(smallest, folded)
		}
		return smallest
	}, name)
}

// rowReader is the part of a database or a transaction a lookup needs.
type rowReader interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// registeredCluster returns the registry's spelling of name, and whether the
// cluster is registered at all.
func registeredCluster(db rowReader, name string) (spelling string, registered bool, err error) {
	rows, err := db.Query(`SELECT name FROM clusters`)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	wanted := clusterKey(name)
	for rows.Next() {
		var candidate string
		if err := rows.Scan(&candidate); err != nil {
			return "", false, err
		}
		if clusterKey(candidate) == wanted {
			return candidate, true, rows.Err()
		}
	}
	return "", false, rows.Err()
}

const (
	clusterScopePrefix = "cluster:"
	// clusterIdentityBackupKey holds what the reconciliation changed, as it was
	// before, so that it can be put back by hand.
	clusterIdentityBackupKey = "clusters.identity_backup"
	// clusterPolicyConflictsKey holds, per cluster, the policy scopes that were
	// saved under another spelling with different contents and are not applied.
	clusterPolicyConflictsKey = "clusters.policy_conflicts"
)

// clusterIdentitySnapshot is the rollback copy: every row the reconciliation
// may rewrite, as it stood.
type clusterIdentitySnapshot struct {
	TakenAt  int64             `json:"taken_at"`
	Clusters []Cluster         `json:"clusters"`
	Nodes    map[string]string `json:"nodes"`    // node id -> cluster, as spelled
	Policies map[string]string `json:"policies"` // scope -> override JSON
}

// reconcileClusterIdentity brings what an older catalog holds under one
// identity: one registry row per cluster, every node spelled as that row is,
// and the cluster's policy under that row's scope. It changes nothing in a
// catalog that already agrees, and it keeps a copy of what it changes.
//
// Two policy rows for one cluster with different contents cannot be merged
// without choosing for the operator. The one under the registry's spelling
// stays in force, the other is left where it is, unused, and the cluster is
// marked until the operator saves its policy.
func (s *Store) reconcileClusterIdentity() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	before, err := readClusterIdentity(tx)
	if err != nil {
		return err
	}
	spellingOf := canonicalSpellings(before.Clusters)
	changed := false

	for _, cluster := range before.Clusters {
		if spellingOf[clusterKey(cluster.Name)] == cluster.Name {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM clusters WHERE name=?`, cluster.Name); err != nil {
			return err
		}
		changed = true
	}
	for nodeID, spelled := range before.Nodes {
		registered, known := spellingOf[clusterKey(spelled)]
		if !known || registered == spelled {
			continue
		}
		if _, err := tx.Exec(`UPDATE nodes SET cluster=? WHERE id=?`, registered, nodeID); err != nil {
			return err
		}
		changed = true
	}
	conflicts, policiesChanged, err := reconcileClusterPolicies(tx, before.Policies, spellingOf)
	if err != nil {
		return err
	}
	if !changed && !policiesChanged && len(conflicts) == 0 {
		return nil
	}
	if err := keepClusterIdentityBackup(tx, before); err != nil {
		return err
	}
	if err := saveClusterPolicyConflicts(tx, conflicts); err != nil {
		return err
	}
	return tx.Commit()
}

func readClusterIdentity(tx *sql.Tx) (clusterIdentitySnapshot, error) {
	snapshot := clusterIdentitySnapshot{TakenAt: now(), Nodes: map[string]string{}, Policies: map[string]string{}}
	registered, err := registeredClusters(tx)
	if err != nil {
		return snapshot, err
	}
	snapshot.Clusters = registered
	if err := readPairs(tx, `SELECT id, cluster FROM nodes`, snapshot.Nodes); err != nil {
		return snapshot, err
	}
	err = readPairs(tx, `SELECT scope, json FROM policy_overrides WHERE scope LIKE 'cluster:%'`, snapshot.Policies)
	return snapshot, err
}

// registeredClusters is the registry, oldest row first. Its rows are closed
// before it returns: the catalog serves one query at a time.
func registeredClusters(tx *sql.Tx) ([]Cluster, error) {
	rows, err := tx.Query(`SELECT name, description, color, created_at FROM clusters ORDER BY created_at, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var registered []Cluster
	for rows.Next() {
		cluster := Cluster{}
		if err := rows.Scan(&cluster.Name, &cluster.Description, &cluster.Color, &cluster.CreatedAt); err != nil {
			return nil, err
		}
		registered = append(registered, cluster)
	}
	return registered, rows.Err()
}

func readPairs(tx *sql.Tx, query string, into map[string]string) error {
	rows, err := tx.Query(query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return err
		}
		into[key] = value
	}
	return rows.Err()
}

// canonicalSpellings picks, for each cluster identity, the spelling that stays:
// the registry row created first, which is the order the rows are read in.
func canonicalSpellings(registered []Cluster) map[string]string {
	spellingOf := map[string]string{}
	for _, cluster := range registered {
		key := clusterKey(cluster.Name)
		if _, taken := spellingOf[key]; !taken {
			spellingOf[key] = cluster.Name
		}
	}
	return spellingOf
}

// reconcileClusterPolicies moves a policy saved under another spelling of a
// cluster to the registry's scope when nothing is there, drops one that says
// the same as what is there, and reports one that says something else.
func reconcileClusterPolicies(tx *sql.Tx, policies map[string]string, spellingOf map[string]string) (conflicts map[string][]string, changed bool, err error) {
	conflicts = map[string][]string{}
	inForce := map[string]string{}
	for scope, override := range policies {
		inForce[scope] = override
	}
	scopes := make([]string, 0, len(policies))
	for scope := range policies {
		scopes = append(scopes, scope)
	}
	sort.Strings(scopes)
	for _, scope := range scopes {
		spelled := strings.TrimPrefix(scope, clusterScopePrefix)
		registered, known := spellingOf[clusterKey(spelled)]
		if !known || registered == spelled {
			continue
		}
		target := ClusterScope(registered)
		current, occupied := inForce[target]
		if occupied && current != policies[scope] {
			conflicts[registered] = append(conflicts[registered], scope)
			continue
		}
		statement, args := `UPDATE policy_overrides SET scope=? WHERE scope=?`, []any{target, scope}
		if occupied {
			statement, args = `DELETE FROM policy_overrides WHERE scope=?`, []any{scope}
		}
		if _, err := tx.Exec(statement, args...); err != nil {
			return nil, false, err
		}
		inForce[target] = policies[scope]
		changed = true
	}
	return conflicts, changed, nil
}

func keepClusterIdentityBackup(tx *sql.Tx, before clusterIdentitySnapshot) error {
	copyJSON, err := json.Marshal(before)
	if err != nil {
		return err
	}
	// One copy per reconciliation that changed something: an earlier one is the
	// older state and is never written over.
	key := fmt.Sprintf("%s.%d", clusterIdentityBackupKey, before.TakenAt)
	_, err = tx.Exec(`INSERT INTO settings(key, value) VALUES(?,?) ON CONFLICT(key) DO NOTHING`, key, string(copyJSON))
	return err
}

func saveClusterPolicyConflicts(tx *sql.Tx, conflicts map[string][]string) error {
	if len(conflicts) == 0 {
		return nil
	}
	known := map[string][]string{}
	var stored string
	if err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, clusterPolicyConflictsKey).Scan(&stored); err == nil {
		_ = json.Unmarshal([]byte(stored), &known)
	}
	for cluster, scopes := range conflicts {
		known[cluster] = scopes
	}
	merged, err := json.Marshal(known)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO settings(key, value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		clusterPolicyConflictsKey, string(merged))
	return err
}

// ClusterPolicyConflicts returns, per cluster, the policy scopes that were found
// under another spelling of its name with different contents. They are not
// applied; the cluster's own policy is.
func (s *Store) ClusterPolicyConflicts() map[string][]string {
	conflicts := map[string][]string{}
	stored, _ := s.GetSetting(clusterPolicyConflictsKey, "")
	if stored != "" {
		_ = json.Unmarshal([]byte(stored), &conflicts)
	}
	return conflicts
}

// SettleClusterPolicyConflict records that the operator has decided a cluster's
// policy: the rows left under other spellings are removed and the mark with
// them. The rollback copy still holds what they said.
func (s *Store) SettleClusterPolicyConflict(cluster string) error {
	conflicts := s.ClusterPolicyConflicts()
	scopes, marked := conflicts[cluster]
	if !marked {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, scope := range scopes {
		if _, err := tx.Exec(`DELETE FROM policy_overrides WHERE scope=?`, scope); err != nil {
			return err
		}
	}
	delete(conflicts, cluster)
	remaining, err := json.Marshal(conflicts)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO settings(key, value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		clusterPolicyConflictsKey, string(remaining)); err != nil {
		return err
	}
	return tx.Commit()
}
