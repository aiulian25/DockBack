package config

import (
	"path/filepath"
	"strings"
)

// theFolderItself is how filepath.Rel names a folder relative to itself.
const theFolderItself = "."

// ScratchFoldersInBackups names the folders directly in BackupsDir that hold
// DockBack's own scratch. The work folder is one by default (.work). Startup
// makes them whether or not the backups drive is mounted, so they say nothing
// about the drive (storage.MountBacked).
func (c *Config) ScratchFoldersInBackups() []string {
	scratch := []string{}
	for _, dir := range []string{c.TmpDir, c.WorkDir} {
		if top, inside := topFolderInside(c.BackupsDir, dir); inside {
			scratch = append(scratch, top)
		}
	}
	return scratch
}

// topFolderInside names the folder directly in parent that dir is, or is under.
func topFolderInside(parent, dir string) (top string, inside bool) {
	relative, err := filepath.Rel(parent, dir)
	if err != nil || relative == theFolderItself || !filepath.IsLocal(relative) {
		return "", false
	}
	return strings.Split(relative, string(filepath.Separator))[0], true
}
