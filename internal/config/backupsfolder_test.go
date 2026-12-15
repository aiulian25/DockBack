package config

import (
	"path/filepath"
	"slices"
	"testing"
)

// The backups folder is asked whether it holds anything, to tell a drive that is
// not mounted. Startup makes DockBack's scratch folders whether the drive is there
// or not, so the ones inside the backups folder have to be named and looked past.

const (
	backupsFolderUnderTest = "/app/backups"
	temporaryFolderOutside = "/tmp"
	backupsDirSetting      = "DOCKBACK_BACKUPS_DIR"
	workDirSetting         = "DOCKBACK_WORK_DIR"
	defaultWorkFolder      = ".work"
)

func TestTheScratchFoldersInTheBackupsFolderAreNamed(t *testing.T) {
	layouts := []struct {
		name, temporary, work string
		wanted                []string
	}{
		{"the work folder where it is by default", temporaryFolderOutside, "/app/backups/.work", []string{".work"}},
		{"the work folder on another disk", temporaryFolderOutside, "/mnt/scratch/work", []string{}},
		{"the work folder deeper in the backups folder", temporaryFolderOutside, "/app/backups/scratch/work", []string{"scratch"}},
		{"the temporary folder in the backups folder too", "/app/backups/.tmp", "/app/backups/.work", []string{".tmp", ".work"}},
		{"the backups folder itself as the work folder", temporaryFolderOutside, "/app/backups", []string{}},
		{"a folder beside the backups folder whose name starts the same", temporaryFolderOutside, "/app/backups-work", []string{}},
		{"the folder the backups folder is in", temporaryFolderOutside, "/app", []string{}},
		{"the work folder written the long way round", temporaryFolderOutside, "/app/backups/../backups/.work", []string{".work"}},
	}
	for _, layout := range layouts {
		t.Run(layout.name, func(t *testing.T) {
			settings := &Config{BackupsDir: backupsFolderUnderTest, TmpDir: layout.temporary, WorkDir: layout.work}
			if got := settings.ScratchFoldersInBackups(); !slices.Equal(got, layout.wanted) {
				t.Errorf("named %q, want %q", got, layout.wanted)
			}
		})
	}
}

// With nothing set, the work folder is in the backups folder, which is why that
// folder is never empty.
func TestTheWorkFolderIsInTheBackupsFolderUnlessItIsSetElsewhere(t *testing.T) {
	backups := t.TempDir()
	t.Setenv(backupsDirSetting, backups)
	t.Setenv(workDirSetting, "")
	settings, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := settings.ScratchFoldersInBackups(); !slices.Equal(got, []string{defaultWorkFolder}) {
		t.Errorf("named %q, want the work folder alone", got)
	}

	t.Setenv(workDirSetting, filepath.Join(t.TempDir(), "work"))
	settings, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := settings.ScratchFoldersInBackups(); len(got) != 0 {
		t.Errorf("a work folder on another disk was named as one in the backups folder: %q", got)
	}
}
