package api

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"dockback/internal/backup"
	"dockback/internal/dockercli"
)

const (
	nodeWithAHelper       = "n1"
	folderTheHelperReads  = "/srv/shared"
	backedUpContainer     = "app"
	otherWriterOnFolder   = "app-writer"
	helperAsDockerNamesIt = "nice_hellman"
	mountedAt             = "/data"
)

func onTheSharedFolder(name string) *dockercli.Container {
	return &dockercli.Container{ID: name + "-id", Name: name, Mounts: []dockercli.Mount{
		{Type: "bind", Source: folderTheHelperReads, Destination: mountedAt, RW: true},
	}}
}

// helperReadingTheFolder is a size-measuring helper as the inventory holds it
// while it runs: listed with the mounts it borrows from the backed-up container.
func helperReadingTheFolder() *dockercli.Container {
	helper := onTheSharedFolder(helperAsDockerNamesIt)
	helper.Helper = true
	return helper
}

// asTheCacheHoldsThem passes the containers through the form the inventory is
// saved in and read back from when DockBack starts.
func asTheCacheHoldsThem(t *testing.T, containers ...*dockercli.Container) []*dockercli.Container {
	t.Helper()
	saved, err := json.Marshal(nodeInvBlob{Containers: containers})
	if err != nil {
		t.Fatal(err)
	}
	var readBack nodeInvBlob
	if err := json.Unmarshal(saved, &readBack); err != nil {
		t.Fatal(err)
	}
	return readBack.Containers
}

func mountsOfTheBackedUpContainer() []backup.MountInfo {
	return []backup.MountInfo{{Type: "bind", Source: folderTheHelperReads, Destination: mountedAt, Selected: true}}
}

func alsoMountedIn(s *Server) []string {
	mounts := mountsOfTheBackedUpContainer()
	s.annotateSharedMounts(nodeWithAHelper, backedUpContainer+"-id", mounts)
	return mounts[0].SharedWith
}

func manifestOfTheBackedUpContainer() *backup.Manifest {
	return &backup.Manifest{Volumes: []backup.VolumeRef{{Type: "bind", Source: folderTheHelperReads, Destination: mountedAt}}}
}

// The failure matrix's shared-writers row, as it failed: the list named
// "app-writer nice_hellman" where it was to name the one other writer.
func TestTheMountPickerDoesNotNameAHelperAsAlsoMountingAFolder(t *testing.T) {
	s := sharedDataServer(onTheSharedFolder(backedUpContainer), onTheSharedFolder(otherWriterOnFolder), helperReadingTheFolder())

	if named := alsoMountedIn(s); !slices.Equal(named, []string{otherWriterOnFolder}) {
		t.Fatalf("also mounted in %v, want only %s", named, otherWriterOnFolder)
	}
}

func TestAFolderOnlyAHelperReadsIsNotShownAsShared(t *testing.T) {
	s := sharedDataServer(onTheSharedFolder(backedUpContainer), helperReadingTheFolder())

	if named := alsoMountedIn(s); len(named) != 0 {
		t.Fatalf("a folder one container mounts is shown as also mounted in %v", named)
	}
}

func TestAHelperReadBackFromTheCacheIsStillNotNamed(t *testing.T) {
	s := sharedDataServer(asTheCacheHoldsThem(t, onTheSharedFolder(backedUpContainer), onTheSharedFolder(otherWriterOnFolder), helperReadingTheFolder())...)

	if named := alsoMountedIn(s); !slices.Equal(named, []string{otherWriterOnFolder}) {
		t.Fatalf("also mounted in %v, want only %s", named, otherWriterOnFolder)
	}
}

func TestARestoreDoesNotWarnThatAHelperSharesItsData(t *testing.T) {
	s := sharedDataServer(onTheSharedFolder(backedUpContainer), onTheSharedFolder(otherWriterOnFolder), helperReadingTheFolder())

	warnings := s.sharedDataWarnings(nodeWithAHelper, manifestOfTheBackedUpContainer(), backedUpContainer)

	if len(warnings) != 1 || !strings.Contains(warnings[0], otherWriterOnFolder) {
		t.Fatalf("want one warning, naming %s, got %v", otherWriterOnFolder, warnings)
	}
}

func TestARestoreBesideOnlyAHelperWarnsOfNothing(t *testing.T) {
	s := sharedDataServer(onTheSharedFolder(backedUpContainer), helperReadingTheFolder())

	if warnings := s.sharedDataWarnings(nodeWithAHelper, manifestOfTheBackedUpContainer(), backedUpContainer); len(warnings) != 0 {
		t.Fatalf("a restore was warned that a helper shares its data: %v", warnings)
	}
}
