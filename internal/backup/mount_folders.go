package backup

import (
	"encoding/json"
	"errors"
	"path"
	"sort"
	"strings"

	"dockback/internal/dockercli"
)

// MountFoldersKey belongs to the server, never to the individual containers.
func MountFoldersKey(node string) string { return "mount-folders:" + node }

// Folder rules compare Docker's reported Linux paths. Never walk the host,
// resolve a symlink on the controller, or give a helper a new host mount.
func ValidMountFolder(dir string) bool {
	return path.IsAbs(dir) && dir != "/" && len(dir) <= 4096 && path.Clean(dir) == dir &&
		!strings.ContainsAny(dir, "\x00\r\n") && backupableBind(dir)
}

func ParseMountFolders(raw string) ([]string, error) {
	if raw == "" {
		return []string{}, nil
	}
	var paths []string
	if json.Unmarshal([]byte(raw), &paths) != nil || paths == nil || len(paths) > 128 {
		return nil, errors.New("expected a list of up to 128 folders")
	}
	sort.Strings(paths)
	for i, p := range paths {
		if !ValidMountFolder(p) || (i > 0 && p == paths[i-1]) {
			return nil, errors.New("use distinct absolute host folders without traversal or system paths")
		}
	}
	return paths, nil
}

func (e *Engine) mountFolders(node string) []string {
	raw, err := e.Store.GetSetting(MountFoldersKey(node), "")
	if err != nil || raw == "" {
		return nil
	}
	rules, _ := ParseMountFolders(raw)
	return rules
}

// A match always requires a child path. Selecting a parent as a whole could
// accidentally include every other app via an agent's broad host mount.
func inheritedFolder(source string, folders []string) string {
	if path.Clean(source) != source || !backupableBind(source) {
		return ""
	}
	for _, folder := range folders {
		if strings.HasPrefix(source, folder+"/") {
			return folder
		}
	}
	return ""
}

// Use the live Docker label even before the label reconciliation job runs.
func labelExclusions(labels map[string]string) []string {
	var out []string
	for _, d := range strings.Split(labels["dockback.mounts.exclude"], ",") {
		if d = strings.TrimSpace(d); d != "" {
			out = append(out, d)
		}
	}
	return out
}

// Overlay the policy in memory. Never persist a folder match as a manual
// selection. Removing a rule restores each mount's previous behavior.
func effectiveMountSelection(raw string, candidates []MountInfo, folders []string, labels map[string]string) ([]string, map[string]bool, map[string]bool, bool, map[string]string) {
	sel, offered, reviewed, saved := decodeSelection(raw)
	if exclude := labelExclusions(labels); len(exclude) > 0 {
		var dests []string
		for _, m := range candidates {
			dests = append(dests, m.Destination)
		}
		fixed := setOf(dests)
		return selectionByLabel(dests, exclude), fixed, fixed, true, nil
	}
	if len(folders) == 0 {
		return sel, offered, reviewed, saved, nil
	}
	included := setOf(sel)
	matched := map[string]string{}
	for _, m := range candidates {
		dest := m.Destination
		if m.Type != "bind" || reviewed[dest] && offered[dest] {
			continue
		}
		folder := inheritedFolder(m.Source, folders)
		if folder == "" {
			continue
		}
		matched[dest] = folder
		if !included[dest] {
			sel = append(sel, dest)
			included[dest] = true
		}
	}
	if len(matched) > 0 {
		if offered == nil {
			offered = map[string]bool{}
			if saved {
				for _, m := range candidates {
					if !newlyOffered(m, nil) {
						offered[m.Destination] = true
					}
				}
			}
		}
		for dest := range matched {
			offered[dest] = true
		}
		saved = true
	}
	return sel, offered, reviewed, saved, matched
}

// InventorySelection lets shared-bind planning see the same folder policy as
// the engine, even before a container's first backup.
func (e *Engine) InventorySelection(node string, c *dockercli.Container) ([]string, bool) {
	raw, _ := e.Store.GetSetting(mountSelKey(node, c.Name), "")
	folders := e.mountFolders(node)
	var candidates []MountInfo
	if len(folders) > 0 || len(labelExclusions(c.Labels)) > 0 {
		eligible := setOf(candidateMountDests(c.Mounts))
		for _, m := range c.Mounts {
			if eligible[m.Destination] {
				candidates = append(candidates, MountInfo{Destination: m.Destination, Type: m.Type, Source: m.Source, RW: m.RW})
			}
		}
	}
	sel, _, _, ok, _ := effectiveMountSelection(raw, candidates, folders, c.Labels)
	return sel, ok
}
