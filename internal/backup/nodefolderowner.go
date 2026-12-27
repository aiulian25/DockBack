package backup

import (
	"fmt"
	"strings"
)

// Whose a rebuilt stack folder is on one machine.
//
// A backup records the owner a folder had where it was captured, and that
// number names a different account on a machine that numbers its users
// differently: the folder and its mode-600 compose and .env files then come
// back unreadable to the person who runs Compose there. DockBack reaches a
// machine through its Docker daemon and cannot tell who that person is, so the
// operator says it once per machine. It comes before every other answer for a
// folder this restore makes; a folder that is already there under an owner of
// its own keeps that owner.

const nodeFolderOwnerKey = "restore.folder_owner"

func nodeFolderOwnerKeyFor(nodeID string) string {
	return nodeFolderOwnerKey + "." + nodeID
}

// NodeFolderOwner is the "uid:gid" rebuilt folders go to on this machine, ""
// when the operator has named none.
func (e *Engine) NodeFolderOwner(nodeID string) string {
	stored, _ := e.Store.GetSetting(nodeFolderOwnerKeyFor(nodeID), "")
	userID, groupID, ok := ParseOwnership(stored)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d:%d", userID, groupID)
}

// SetNodeFolderOwner names the owner, or forgets it when spec is empty.
func (e *Engine) SetNodeFolderOwner(nodeID, spec string) error {
	key := nodeFolderOwnerKeyFor(nodeID)
	if strings.TrimSpace(spec) == "" {
		return e.Store.SetSetting(key, "")
	}
	userID, groupID, ok := ParseOwnership(spec)
	if !ok {
		return fmt.Errorf("the folder owner must be written as uid:gid, two numbers between 0 and %d — for example 1000:1000", maxID)
	}
	return e.Store.SetSetting(key, fmt.Sprintf("%d:%d", userID, groupID))
}

// folderOwnerOnNode puts the machine's own answer before the one the backup
// and its containers give.
func folderOwnerOnNode(nodeOwner, otherwise string) string {
	if nodeOwner != "" {
		return nodeOwner
	}
	return otherwise
}
