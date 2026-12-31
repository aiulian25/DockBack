package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ErrNodeNotForgotten is the refusal to purge a node that is in use again: an
// Undo arrived, and nothing of that node's may be removed.
var ErrNodeNotForgotten = errors.New("the node is not forgotten")

// nodeMapKeySeparator joins a node id and a container name in the settings that
// hold one JSON object for the whole fleet.
const nodeMapKeySeparator = "\x00"

// StandbyFallbackRemovedDetail is what a standby shows once the server it would
// have failed over to has been permanently removed.
const StandbyFallbackRemovedDetail = "The fallback server for this standby was permanently removed. Choose another fallback server."

// NodePurge says what the permanent removal of a node took with it.
type NodePurge struct {
	// StandbysRemoved counts the standby rehearsals of the node's own containers.
	StandbysRemoved int64
	// FallbackLost are the standbys of OTHER servers that rehearsed onto this
	// node. They are kept, marked as having no proof, for their owners to repoint.
	FallbackLost []Standby
}

// nodeSettingPatterns are the LIKE patterns of every settings key that names a
// node: per-container preferences, the node's own, and bookkeeping. One list, so
// a key family added later is removed with its node by adding it here.
func nodeSettingPatterns(nodeID string) []string {
	perContainerByColon := []string{"pause", "backupopts", "hooks", "export"}
	perContainerByDot := []string{
		"mounts", "backup.ratio", "restore.ownership", "restore.stepup", "restore.health_timeout_seconds",
		"backup.require_write_only", "backup.cleanup_export", "backup.exclude_regenerable", "backup.bind_skip_gib",
	}
	patterns := []string{
		"schedule.missing_since:" + nodeID + "/%",
		"labelpolicy:" + nodeID + nodeMapKeySeparator + "%",
	}
	for _, family := range perContainerByColon {
		patterns = append(patterns, family+":"+nodeID+":%")
	}
	for _, family := range perContainerByDot {
		patterns = append(patterns, family+"."+nodeID+".%")
	}
	return patterns
}

// nodeSettingKeys are the settings held once per node.
func nodeSettingKeys(nodeID string) []string {
	return []string{"sidecar.pin." + nodeID, "ignored:" + nodeID, "restore.folder_owner." + nodeID}
}

// nodeTables are the tables whose rows belong to one node and go with it.
var nodeTables = []string{"node_inventory", "node_events", "node_health", "ssh_hostkeys"}

// PurgeForgottenNode permanently removes a forgotten node and everything in the
// catalog that exists only because of it, in one transaction: either all of it
// goes or none does, and a failure is returned so the purge is tried again.
//
// Removed: the node's row, its cached inventory, event counts, health samples
// and pinned host key, every setting and policy override keyed by it, its
// entries in the fleet-wide maps named in nodeKeyedMaps, and the standby
// rehearsals of its own containers. A standby of another server that used this
// node as its fallback is kept and marked, and returned so its owner can be told:
// only rows still pointing at this node are touched, so one that was repointed
// in the meantime is left alone.
//
// Not touched: backups, including ones whose deletion is incomplete, and
// workload holds. Those are settled before a node may be purged.
//
// A node that is no longer forgotten is refused with ErrNodeNotForgotten. One
// whose row is already gone still has its leftovers removed.
func (s *Store) PurgeForgottenNode(nodeID string, nodeKeyedMaps []string, markedAt int64) (NodePurge, error) {
	var purge NodePurge
	tx, err := s.db.Begin()
	if err != nil {
		return purge, err
	}
	defer tx.Rollback()

	var deletedAt int64
	err = tx.QueryRow(`SELECT deleted_at FROM nodes WHERE id=?`, nodeID).Scan(&deletedAt)
	nodeRowGone := errors.Is(err, sql.ErrNoRows)
	if err != nil && !nodeRowGone {
		return purge, err
	}
	if !nodeRowGone && deletedAt == 0 {
		return purge, ErrNodeNotForgotten
	}

	if _, err := tx.Exec(`DELETE FROM policy_overrides WHERE scope=? OR scope LIKE ?`,
		NodeScope(nodeID), "container:"+nodeID+"/%"); err != nil {
		return purge, err
	}
	for _, pattern := range nodeSettingPatterns(nodeID) {
		if _, err := tx.Exec(`DELETE FROM settings WHERE key LIKE ?`, pattern); err != nil {
			return purge, err
		}
	}
	for _, key := range nodeSettingKeys(nodeID) {
		if _, err := tx.Exec(`DELETE FROM settings WHERE key=?`, key); err != nil {
			return purge, err
		}
	}
	for _, setting := range nodeKeyedMaps {
		if err := dropNodeFromMapSetting(tx, setting, nodeID); err != nil {
			return purge, err
		}
	}
	if purge.FallbackLost, err = markFallbackLost(tx, nodeID, markedAt); err != nil {
		return purge, err
	}
	removed, err := tx.Exec(`DELETE FROM standby WHERE node_id=?`, nodeID)
	if err != nil {
		return purge, err
	}
	purge.StandbysRemoved, _ = removed.RowsAffected()
	for _, table := range nodeTables {
		if _, err := tx.Exec(`DELETE FROM `+table+` WHERE node_id=?`, nodeID); err != nil {
			return purge, err
		}
	}
	if _, err := tx.Exec(`DELETE FROM nodes WHERE id=?`, nodeID); err != nil {
		return purge, err
	}
	return purge, tx.Commit()
}

// markFallbackLost resets the proof of every standby that rehearses onto nodeID
// and returns them as they were. The row becomes a new assignment, so a
// rehearsal still running against the removed node cannot record over the mark.
func markFallbackLost(tx *sql.Tx, nodeID string, markedAt int64) ([]Standby, error) {
	rows, err := tx.Query(`SELECT node_id, target, standby_node, interval_days FROM standby WHERE standby_node=? AND node_id<>?`, nodeID, nodeID)
	if err != nil {
		return nil, err
	}
	var lost []Standby
	for rows.Next() {
		var standby Standby
		if err := rows.Scan(&standby.NodeID, &standby.Target, &standby.StandbyNode, &standby.IntervalDays); err != nil {
			rows.Close()
			return nil, err
		}
		lost = append(lost, standby)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	_, err = tx.Exec(`UPDATE standby SET last_ok=0, boot_ms=0, last_run=?, last_detail=?, assignment=assignment+1
		WHERE standby_node=? AND node_id<>?`, markedAt, StandbyFallbackRemovedDetail, nodeID, nodeID)
	return lost, err
}

// dropNodeFromMapSetting removes a node's entries from a setting that holds one
// JSON object keyed by node id and container name. A setting that is absent or
// holds nothing for the node is left as it is; one that cannot be read as such an
// object is an error, because rewriting it would lose what it holds.
func dropNodeFromMapSetting(tx *sql.Tx, setting, nodeID string) error {
	var stored string
	err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, setting).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	entries := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(stored), &entries); err != nil {
		return fmt.Errorf("setting %s is not a map of entries: %w", setting, err)
	}
	ownedByNode := nodeID + nodeMapKeySeparator
	dropped := false
	for key := range entries {
		if strings.HasPrefix(key, ownedByNode) {
			delete(entries, key)
			dropped = true
		}
	}
	if !dropped {
		return nil
	}
	kept, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE settings SET value=? WHERE key=?`, string(kept), setting)
	return err
}
