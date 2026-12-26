package api

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"dockback/internal/backup"
	"dockback/internal/dockercli"
	"dockback/internal/store"
)

type reviewRow struct {
	backup.MountChoice
	Result string `json:"result"`
}
type reviewContainer struct {
	ID       string      `json:"id"`
	Name     string      `json:"name"`
	State    string      `json:"state"`
	Stack    string      `json:"stack"`
	Revision string      `json:"revision"`
	Locked   bool        `json:"locked"`
	Last     int64       `json:"last"`
	Mounts   []reviewRow `json:"mounts"`
}
type reviewChange struct {
	ID       string            `json:"id"`
	Revision string            `json:"revision"`
	Choices  map[string]string `json:"choices"`
}

func reviewInventory(node string, c *dockercli.Container, raw string) (reviewContainer, error) {
	p, managed := parseDockbackLabels(c.Labels)
	entry := reviewContainer{ID: c.ID, Name: c.Name, State: c.State, Stack: c.Stack, Locked: managed && len(p.ExcludeMounts) > 0}
	rows, err := backup.ReviewMounts(raw, c.Mounts)
	if err != nil {
		return entry, err
	}
	// Container replacement, a different source at the same destination and
	// concurrent edits all invalidate the review. Docker may reorder mounts.
	facts, _ := json.Marshal([]any{node, c.ID, c.Name, entry.Locked, raw, rows})
	entry.Revision = fmt.Sprintf("%x", sha256.Sum256(facts))
	for _, row := range rows {
		entry.Mounts = append(entry.Mounts, reviewRow{row, "unknown"})
	}
	return entry, nil
}

func (c *reviewContainer) annotate(b *store.Backup) {
	c.Last = b.CreatedAt
	var m backup.Manifest
	if b.Status == "success" && b.Verified != "failed" && json.Unmarshal([]byte(b.ManifestJSON), &m) != nil {
		return
	}
	for i := range c.Mounts {
		row := &c.Mounts[i]
		if b.Status == "failed" || b.Verified == "failed" {
			row.Result = "failed"
			continue
		}
		if b.Status != "success" {
			continue
		}
		for _, v := range m.Volumes {
			if v.Destination != row.Destination {
				continue
			}
			if row.Type == "bind" && v.Type == "bind" && v.Source == row.Source ||
				row.Type == "volume" && v.Type != "bind" && v.Name != "" && v.Name == row.Name {
				row.Result = "included"
			}
		}
		for _, v := range m.SkippedMounts {
			if v.Destination == row.Destination && v.Type == row.Type && v.Source != "" && v.Source == row.Source {
				row.Result = "skipped"
			}
		}
	}
}

func (s *Server) handleMountReview(w http.ResponseWriter, r *http.Request) {
	node := r.PathValue("id")
	var body struct {
		Changes []reviewChange `json:"changes"`
	}
	if r.Method == http.MethodPut && (readJSON(r, &body) != nil || len(body.Changes) == 0) {
		errJSON(w, 400, "Choose at least one mount")
		return
	}
	cli, err := s.reg.Get(node)
	if err != nil {
		errJSON(w, 502, err.Error())
		return
	}
	containers, err := dockercli.ListContainers(r.Context(), cli)
	if err != nil {
		errJSON(w, 502, err.Error())
		return
	}
	s.applyMountReview(w, r, node, containers, body.Changes)
}

func (s *Server) applyMountReview(w http.ResponseWriter, r *http.Request, node string, containers []*dockercli.Container, changes []reviewChange) {
	pending := map[string]reviewChange{}
	for _, edit := range changes {
		if _, ok := pending[edit.ID]; ok || edit.ID == "" || len(edit.Choices) == 0 {
			errJSON(w, 400, "Invalid or repeated container")
			return
		}
		pending[edit.ID] = edit
	}
	const conflict = "Mounts or choices changed. Reload and review before saving."
	expected, values := map[string]string{}, map[string]string{}
	result := []reviewContainer{}
	count := 0
	for _, c := range containers {
		if c.Helper || c.ID == "" || c.Name == "" || c.Labels["dockback.restore.stage"] != "" {
			continue
		}
		edit, editing := pending[c.ID]
		if r.Method == http.MethodPut && !editing {
			continue
		}
		key := backup.MountSelectionKey(node, c.Name)
		raw, err := s.store.GetSetting(key, "")
		if err != nil {
			errJSON(w, 500, "Could not read mount settings")
			return
		}
		entry, err := reviewInventory(node, c, raw)
		if err != nil {
			errJSON(w, 500, "Unreadable mount settings for "+c.Name)
			return
		}
		if editing {
			if entry.Locked {
				errJSON(w, 403, "Mounts are managed by Docker labels for "+c.Name)
				return
			}
			if edit.Revision != entry.Revision {
				errJSON(w, 409, conflict)
				return
			}
			next, err := backup.EditMountChoices(raw, c.Mounts, edit.Choices)
			if err != nil {
				errJSON(w, 400, err.Error())
				return
			}
			expected[key], values[key] = raw, next
			delete(pending, c.ID)
			count += len(edit.Choices)
		} else if len(entry.Mounts) > 0 {
			b, err := s.store.LastMountBackup(node, c.Name)
			if err != nil {
				errJSON(w, 500, "Could not read backup history")
				return
			}
			if b != nil {
				entry.annotate(b)
			}
			result = append(result, entry)
		}
	}
	if r.Method == http.MethodGet {
		writeJSON(w, 200, result)
		return
	}
	if len(pending) > 0 {
		errJSON(w, 409, conflict)
		return
	}
	if err := s.store.SetSettingsIf(expected, values); err != nil {
		if errors.Is(err, store.ErrSettingsChanged) {
			errJSON(w, 409, conflict)
		} else {
			errJSON(w, 500, "Could not save mount choices")
		}
		return
	}
	_ = s.store.Audit(userFrom(r), "mounts.review", node, fmt.Sprintf("%d choices across %d containers", count, len(values)))
	writeJSON(w, 200, map[string]int{"saved": count})
}
