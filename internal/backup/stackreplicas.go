package backup

import (
	"fmt"
	"strings"

	"dockback/internal/store"
)

// A compose service scaled to several containers is backed up container by
// container, and a stack restore takes one backup per service: the newest.
// The other containers' backups are not part of it. That is the agreed
// behaviour, on the condition that it is never silent: the plan and the run
// name every container that is left out and say where to restore it from.

// StackReplica is another container of a service that has a backup of its own
// which a stack restore does not use.
type StackReplica struct {
	TargetName string `json:"target_name"`
	BackupID   string `json:"backup_id"`
	CreatedAt  int64  `json:"created_at"`
}

// replicasLeftOut returns, for each service of the selection, the containers of
// that service whose newest backup is not the one selected. Pure.
func replicasLeftOut(byService map[string]*stackService, containers []store.StackContainerBackup) map[string][]StackReplica {
	leftOut := map[string][]StackReplica{}
	for _, container := range containers {
		chosen, selected := byService[container.Service]
		if !selected || chosen.backup == nil || chosen.backup.TargetName == container.TargetName {
			continue
		}
		leftOut[container.Service] = append(leftOut[container.Service], StackReplica{
			TargetName: container.TargetName, BackupID: container.BackupID, CreatedAt: container.CreatedAt,
		})
	}
	return leftOut
}

// replicaWarning is the run log's line for one service with containers left out.
func replicaWarning(service, restored string, leftOut []StackReplica) string {
	names := make([]string, 0, len(leftOut))
	for _, replica := range leftOut {
		names = append(names, replica.TargetName)
	}
	return fmt.Sprintf("Service %q runs as more than one container. This restore brings back %s only. Not restored here, each with a backup of its own: %s. Restore them one at a time from the Backups page if you need their data.",
		service, restored, strings.Join(names, ", "))
}

// warnOfReplicasLeftOut says in the run log which containers a stack restore
// does not cover. A catalog read that fails is said too, since the restore
// then cannot tell.
func (e *Engine) warnOfReplicasLeftOut(logID, nodeID, project string, order []*stackService, byService map[string]*stackService) {
	containers, err := e.Store.StackContainerBackups(nodeID, project)
	if err != nil {
		e.logf(logID, "WARN", "Could not check whether any service of %q runs as more than one container (%v). If one does, only one of its containers is restored here.", project, err)
		return
	}
	leftOut := replicasLeftOut(byService, containers)
	for _, s := range order {
		if others := leftOut[s.service]; len(others) > 0 {
			e.logf(logID, "WARN", "%s", replicaWarning(s.service, s.backup.TargetName, others))
		}
	}
}
