package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"dockback/internal/backup"
)

// The owner rebuilt stack folders get on one machine, which the restore
// dialogs show and save for the machine a restore lands on.

// loginOwnerTimeout bounds the read of the SSH account's ids, so a dialog
// never waits on a node that has gone quiet for an offer it can do without.
const loginOwnerTimeout = 5 * time.Second

const folderOwnerFormatMessage = "the folder owner must be written as uid:gid — two numbers, for example 1000:1000"

// handleGetNodeFolderOwner answers with the owner saved for this machine and,
// on an SSH node, the ids of the account DockBack signs in with, as an offer.
func (s *Server) handleGetNodeFolderOwner(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetNode(id); err != nil {
		errJSON(w, http.StatusNotFound, "node not found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), loginOwnerTimeout)
	defer cancel()
	writeJSON(w, http.StatusOK, map[string]any{
		"folder_owner": s.engine.NodeFolderOwner(id),
		"suggested":    s.engine.Reg.LoginOwner(ctx, id),
	})
}

// handleSetNodeFolderOwner saves the owner, or forgets it when it is empty.
// Auth + CSRF gated and audited, like the per-container restore ownership.
func (s *Server) handleSetNodeFolderOwner(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FolderOwner string `json:"folder_owner"`
	}
	if err := readJSON(r, &body); err != nil {
		errJSON(w, http.StatusBadRequest, "invalid request")
		return
	}
	owner := strings.TrimSpace(body.FolderOwner)
	if _, _, ok := backup.ParseOwnership(owner); owner != "" && !ok {
		errJSON(w, http.StatusBadRequest, folderOwnerFormatMessage)
		return
	}
	id := r.PathValue("id")
	node, err := s.store.GetNode(id)
	if err != nil {
		errJSON(w, http.StatusNotFound, "node not found")
		return
	}
	if err := s.engine.SetNodeFolderOwner(id, owner); err != nil {
		errJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = s.store.Audit(userFrom(r), "restore.folder_owner.set", node.Name, "folder_owner="+owner)
	writeJSON(w, http.StatusOK, map[string]any{"folder_owner": s.engine.NodeFolderOwner(id)})
}
