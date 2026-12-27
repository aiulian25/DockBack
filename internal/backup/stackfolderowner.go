package backup

import (
	"context"

	"github.com/docker/docker/client"

	"dockback/internal/dockercli"
)

// Whose a stack's rebuilt folder is.
//
// The services of a project share one folder, so its owner is one answer for
// all of them. A restore of one container asks HostFileOwner about that
// container. A restore of a whole stack asks every service, in the order it
// restores them, and ranks the kinds of answer as HostFileOwner does: a pinned
// owner, or the owner a backup recorded for the folder, of any service comes
// before the ids any service declares. Ranked service by service, the ids a
// database happens to declare would outrank a later service's pin, and the
// folder's own recorded owner where only a later service's backup holds it:
// not every backup of a stack records it.

// stackFolderOwner is the "uid:gid" a stack's folder goes to when it reads as
// root's, which is how one Docker has just made reads. "" when no service knows
// an owner: the folder then stays root's.
//
// A container is read only when no service has a pin or a recorded owner, so a
// stack that had an answer before the declared ids counted keeps that answer.
func (e *Engine) stackFolderOwner(ctx context.Context, cli *client.Client, targetNodeID string, order []*stackService, sopts StackRestoreOptions, logID string) string {
	if owner := e.NodeFolderOwner(targetNodeID); owner != "" {
		return owner
	}
	if owner := e.ownerAMemberKnows(targetNodeID, order); owner != "" {
		return owner
	}
	return e.ownerAMemberDeclares(ctx, cli, targetNodeID, order, sopts, logID)
}

// ownerAMemberKnows is the answer of the first service that has one without a
// container being read: its pinned owner, or the owner its backup recorded for
// the folder.
func (e *Engine) ownerAMemberKnows(targetNodeID string, order []*stackService) string {
	for _, member := range order {
		if !member.hasItsBackup() {
			continue
		}
		userID, groupID, pinned := e.RestoreOwnership(targetNodeID, member.backup.TargetName)
		if owner := pinnedOrRecordedOwner(userID, groupID, pinned, recordedFolderOwner(member.man)); owner != "" {
			return owner
		}
	}
	return ""
}

// ownerAMemberDeclares is the ids of the first service whose container declares
// any that are not root's.
func (e *Engine) ownerAMemberDeclares(ctx context.Context, cli *client.Client, targetNodeID string, order []*stackService, sopts StackRestoreOptions, logID string) string {
	for _, member := range order {
		if !member.hasItsBackup() {
			continue
		}
		environment := e.environmentAsRestored(ctx, cli, member, stackServiceRestoreOptions(member, targetNodeID, sopts), logID)
		if owner := declaredOwner(environment); owner != "" {
			return owner
		}
	}
	return ""
}

// environmentAsRestored is the environment a service's container has once this
// restore is done with it: the container's own on the target node, which a
// restore that rewrites its variables has rewritten by now, and the backup's
// record of the container when the node has none of that name. Nil when
// neither can be read, and the log then names the service.
func (e *Engine) environmentAsRestored(ctx context.Context, cli *client.Client, member *stackService, memberOpts RestoreOptions, logID string) []string {
	inspectBytes, err := e.liveOrArchivedInspect(ctx, cli, member.backup, member.man, memberOpts)
	if err != nil {
		e.logf(logID, "WARN", "Could not read the configuration of %q (%v), so the ids it declares do not count for whose the stack folder is", member.service, err)
		return nil
	}
	return dockercli.ContainerEnv(inspectBytes)
}
