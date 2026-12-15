package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A folder on a drive that is not mounted is still there, and empty. It says of
// every object that it is not there, as Stat's contract has it, and a check took
// that for an archive that had gone. HoldsNothing is how a caller tells that folder
// from one an object has gone from.

var _ MountBacked = (*Local)(nil)

const archiveInAFolder = "node1/web/2026-01-01_00-00-00_abc.dback"

func holdsNothing(t *testing.T, folder *Local) bool {
	t.Helper()
	empty, err := folder.HoldsNothing(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return empty
}

func TestAFolderSaysWhetherItHoldsAnythingAtAll(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "destination")
	folder, err := NewLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	if !holdsNothing(t, folder) {
		t.Error("a folder nothing was written to must hold nothing")
	}

	if _, err := folder.Put(ctx, archiveInAFolder, strings.NewReader("ciphertext")); err != nil {
		t.Fatal(err)
	}
	if holdsNothing(t, folder) {
		t.Error("a folder with an archive in it holds something")
	}

	// The archive is gone and the folders it was in are left: the drive is there.
	if err := folder.Delete(ctx, archiveInAFolder); err != nil {
		t.Fatal(err)
	}
	if holdsNothing(t, folder) {
		t.Error("a folder that still has folders in it is not a drive that is not mounted")
	}

	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if !holdsNothing(t, folder) {
		t.Error("a folder that is gone holds nothing")
	}
}

// DockBack's own backups folder is never empty. It makes its work folder there at
// startup and keeps its app backups in a folder there, with the backups drive or
// without it. Told which folders are its own, the store looks past them.

const (
	ownWorkFolder       = ".work"
	ownAppBackupsFolder = "_app"
	manyOwnFolders      = 24
	ownFolderNumbered   = "own-%02d"
	aFolderIsWrittenAs  = "/"
	openToItsOwner      = 0o700
	readableByItsOwner  = 0o600
)

// hold puts a file at the path in a folder, or a folder when the path ends as one
// is written.
func hold(t *testing.T, root, path string) {
	t.Helper()
	target := filepath.Join(root, filepath.FromSlash(path))
	if strings.HasSuffix(path, aFolderIsWrittenAs) {
		if err := os.MkdirAll(target, openToItsOwner); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.MkdirAll(filepath.Dir(target), openToItsOwner); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("held"), readableByItsOwner); err != nil {
		t.Fatal(err)
	}
}

func numberedOwnFolders() (names, asFolders []string) {
	for number := range manyOwnFolders {
		name := fmt.Sprintf(ownFolderNumbered, number)
		names = append(names, name)
		asFolders = append(asFolders, name+aFolderIsWrittenAs)
	}
	return names, asFolders
}

func TestAFolderHoldingOnlyTheProgramsOwnFoldersHoldsNothing(t *testing.T) {
	itsOwn := []string{ownWorkFolder, ownAppBackupsFolder}
	manyOfItsOwn, eachAsAFolder := numberedOwnFolders()
	folders := []struct {
		name         string
		ownFolders   []string
		holds        []string
		holdsNothing bool
	}{
		{"nothing at all", itsOwn, nil, true},
		{"its work folder", itsOwn, []string{".work/"}, true},
		{"its work folder with scratch left in it", itsOwn, []string{".work/dback-1/volumes.tar"}, true},
		{"its work folder and its app backups", itsOwn, []string{".work/", "_app/app-backup.dbapp"}, true},
		{"many folders of its own", manyOfItsOwn, eachAsAFolder, true},
		{"its own folders and an archive", itsOwn, []string{".work/", "_app/", archiveInAFolder}, false},
		{"its own folders and a file its owner put there", itsOwn, []string{".work/", "_app/", "emptied-on-purpose"}, false},
		{"many folders of its own and an archive", manyOfItsOwn, append([]string{archiveInAFolder}, eachAsAFolder...), false},
		{"many folders of its own and a file its owner put there", manyOfItsOwn, append([]string{"emptied-on-purpose"}, eachAsAFolder...), false},
		{"a folder named as its own is, inside another", itsOwn, []string{"node1/.work/"}, false},
		{"a destination, which has no folders of its own", nil, []string{".work/"}, false},
	}
	for _, found := range folders {
		t.Run(found.name, func(t *testing.T) {
			root := t.TempDir()
			for _, path := range found.holds {
				hold(t, root, path)
			}
			folder, err := NewLocalWithOwnFolders(root, found.ownFolders...)
			if err != nil {
				t.Fatal(err)
			}
			if got := holdsNothing(t, folder); got != found.holdsNothing {
				t.Errorf("holds nothing: %v, want %v", got, found.holdsNothing)
			}
		})
	}
}

// An empty bucket is an answer: nothing can be unmounted from under it.
func TestABucketIsNotAskedWhetherItHoldsAnything(t *testing.T) {
	var bucket Backend = &S3{}
	if _, asked := bucket.(MountBacked); asked {
		t.Error("an object store must not be taken for a folder a drive is mounted at")
	}
}
