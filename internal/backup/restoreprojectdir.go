package backup

import (
	"context"
	"path"
	"strings"

	"github.com/docker/docker/client"

	"dockback/internal/dockercli"
)

// ResolveRestoreProjectDir is shared by previews, the initial existence probe,
// and the writer. A standalone deployment's explicitly captured project folder
// is a fallback only when no destination base was selected.
func ResolveRestoreProjectDir(man *Manifest, name, project, hostBase, fromPath, toPath string) string {
	workingDir := ""
	if man != nil {
		workingDir = man.StackWorkingDir
		if strings.TrimSpace(workingDir) == "" && strings.TrimSpace(hostBase) == "" && man.ProjectFolder != nil {
			workingDir = man.ProjectFolder.Dir
		}
	}
	dir := ResolveStackDir(workingDir, name, hostBase, fromPath, toPath)
	if dir == "" {
		return ""
	}
	if fixed, changed := PreferProjectLeaf(dir, project, firstNonEmpty(toPath, hostBase)); changed {
		dir = fixed
	}
	return path.Clean(dir)
}

func (e *Engine) projectDirsBeforeRestore(ctx context.Context, cli *client.Client, dirs []string, logID string) map[string]bool {
	missing := map[string]bool{}
	seen := map[string]bool{}
	for _, dir := range dirs {
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		wasMissing, err := dockercli.ProjectDirMissing(ctx, cli, dir)
		if err != nil {
			e.logf(logID, "INFO", "Could not establish whether project directory %s existed before recovery (%v); its existing mode will be preserved", dir, err)
			continue
		}
		missing[dir] = wasMissing
	}
	return missing
}
