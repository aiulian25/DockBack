package backup

import (
	"slices"
	"testing"

	"dockback/internal/dockercli"
)

const (
	folderAHelperBorrows = "/srv/app/config"
	// helperNameThatSortsFirst is a name of the kind Docker gives a helper. It
	// sorts before the names of the containers below, which is what decides a tie
	// between sharers.
	helperNameThatSortsFirst = "admiring_albattani"
	imageOfTheHelper         = "alpine:3.20"
	buildOfTheHelper         = "sha256:helper"
)

func readOnlyMountOfTheFolder() dockercli.Mount {
	return dockercli.Mount{Type: mountTypeBind, Source: folderAHelperBorrows, Destination: "/config", RW: false}
}

func containerOnTheFolder(name, image, build string) *dockercli.Container {
	return &dockercli.Container{Name: name, Image: image, ImageID: build, Mounts: []dockercli.Mount{readOnlyMountOfTheFolder()}}
}

// helperBorrowingTheFolder is a helper as the node lists it while it reads
// another container's mounts: with those mounts as its own, read-only.
func helperBorrowingTheFolder() *dockercli.Container {
	helper := containerOnTheFolder(helperNameThatSortsFirst, imageOfTheHelper, buildOfTheHelper)
	helper.Helper = true
	return helper
}

func noStoredSelection(string) map[string]bool { return nil }

func TestAHelperIsNotTheCaptureOwnerOfAFolderItBorrows(t *testing.T) {
	server := containerOnTheFolder("server", "example/server:1", "sha256:server")
	worker := containerOnTheFolder("worker", "example/worker:1", "sha256:worker")

	owners := CoverageMap([]*dockercli.Container{worker, helperBorrowingTheFolder(), server}, noStoredSelection)

	if owners[folderAHelperBorrows] != server.Name {
		t.Fatalf("the folder's capture owner = %q, want %q: a helper is removed within seconds and captures nothing", owners[folderAHelperBorrows], server.Name)
	}
}

func TestAFolderOnlyAHelperBorrowsIsNotASharedOne(t *testing.T) {
	onlyMounter := containerOnTheFolder("server", "example/server:1", "sha256:server")

	owners := CoverageMap([]*dockercli.Container{onlyMounter, helperBorrowingTheFolder()}, noStoredSelection)

	if len(owners) != 0 {
		t.Fatalf("a folder one container mounts was taken for a shared one because a helper was reading it: %v", owners)
	}
}

// The helper image is a plain alpine, and so are many containers of an
// operator's. Listed as a sharer, the helper reads as a second build of the
// same image on one folder.
func TestAHelperIsNotNamedInAVersionSkew(t *testing.T) {
	sameImageOtherBuild := containerOnTheFolder("app", "alpine:3.19", "sha256:app")

	skews := SharedMountSkews([]*dockercli.Container{sameImageOtherBuild, helperBorrowingTheFolder()})

	if len(skews) != 0 {
		t.Fatalf("a helper reading the folder was reported as a version skew: %v", skews[0].Containers())
	}
}

func TestContainersOfTheOperatorsStillShareAFolderBesideAHelper(t *testing.T) {
	olderBuild := containerOnTheFolder("app", "alpine:3.19", "sha256:app")
	newerBuild := containerOnTheFolder("app-cron", "alpine:3.20", "sha256:cron")

	skews := SharedMountSkews([]*dockercli.Container{olderBuild, helperBorrowingTheFolder(), newerBuild})

	if len(skews) != 1 {
		t.Fatalf("two builds of one image on one folder must still be reported once, got %d", len(skews))
	}
	if named := skews[0].Containers(); !slices.Equal(named, []string{olderBuild.Name, newerBuild.Name}) {
		t.Fatalf("the skew names %v, want the two containers of the operator's and no helper", named)
	}
}
