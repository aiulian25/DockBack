package dockercli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// entryNames lists what a folder holds, for a failure message.
func entryNames(t *testing.T, folder string) []string {
	t.Helper()
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// forgejo's scripts and README had to come back from a guide on the 2026-10-04 recovery
// night. The project folder is captured without its bind-mounted data and its
// noise, and restored without replacing anything already there.
func TestProjectFolderRoundTrip(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	project := filepath.Join(t.TempDir(), "forgejo")
	for rel, body := range map[string]string{
		"scripts/backup.sh":   "#!/bin/sh\necho backup\n",
		"README.md":           "how to run this stack\n",
		"data/repo.db":        "bind-mounted data, owned by the volume capture\n",
		"node_modules/x/i.js": "rebuilt by npm\n",
	} {
		p := filepath.Join(project, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(project, "scripts"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(project, "scripts/backup.sh"), 0o755); err != nil {
		t.Fatal(err)
	}

	folder, err := OpenProjectFolder(ctx, c, project)
	if err != nil {
		t.Fatal(err)
	}
	defer folder.Close()
	if owner, own := folder.Owner(ctx), strconv.Itoa(os.Getuid())+":"+strconv.Itoa(os.Getgid()); owner != own {
		t.Errorf("the folder's owner was read as %q, and this test made it as %s", owner, own)
	}
	entries, err := folder.Entries(ctx, []string{"data"}, []string{"node_modules"})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(entries)
	if got := strings.Join(entries, " "); got != "README.md scripts scripts/backup.sh" {
		t.Fatalf("the bind-mounted data and node_modules must not even be walked: %s", got)
	}
	var archive bytes.Buffer
	if _, err := folder.Tar(ctx, entries, &archive, 1<<20); err != nil {
		t.Fatal(err)
	}
	if _, err := folder.Tar(ctx, entries, &bytes.Buffer{}, 100); !errors.Is(err, ErrProjectFolderTooBig) {
		t.Errorf("a capture past its cap must stop: %v", err)
	}

	restored := filepath.Join(t.TempDir(), "forgejo")
	if err := os.MkdirAll(restored, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(restored, "README.md"), []byte("the operator's newer README\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	kept, err := RestoreProjectFolder(ctx, c, restored, "", &archive)
	if err != nil {
		t.Fatal(err)
	}
	if kept != 1 {
		t.Errorf("one existing file must be reported as kept, got %d", kept)
	}
	if got, _ := os.ReadFile(filepath.Join(restored, "README.md")); string(got) != "the operator's newer README\n" {
		t.Errorf("an existing file is never replaced, got %q", got)
	}
	script, err := os.Stat(filepath.Join(restored, "scripts/backup.sh"))
	if err != nil || script.Mode().Perm() != 0o755 {
		t.Fatalf("the missing script must come back executable: %v %v", script, err)
	}
	if dir, _ := os.Stat(filepath.Join(restored, "scripts")); dir == nil || dir.Mode().Perm() != 0o750 {
		t.Errorf("a folder comes back with its own mode, not root's default: %v", dir)
	}
	if _, err := os.Stat(filepath.Join(restored, "data")); !os.IsNotExist(err) {
		t.Errorf("bind-mounted data is the volume capture's, not the project folder's: %v", err)
	}
	// SP-4: the restore is given the folder itself, so it stages what it extracts
	// in the sidecar and leaves nothing beside the folder or in it.
	if beside := entryNames(t, filepath.Dir(restored)); !slices.Equal(beside, []string{"forgejo"}) {
		t.Errorf("the restore left something beside the folder: %v", beside)
	}
	if inside := entryNames(t, restored); !slices.Equal(inside, []string{"README.md", "scripts"}) {
		t.Errorf("the folder holds more than the project's own entries: %v", inside)
	}
}

// SP-4: a restore of one project's folder must not be able to write to the
// project beside it. It was given the folder that holds both.
func TestRestoringAProjectFolderCreatesItAndTouchesNothingBesideIt(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	stacks := t.TempDir()
	const neighboursFile = "neighbour/docker-compose.yml"
	writeFiles(t, stacks, map[string]string{neighboursFile: "services: {}\n"})
	source := filepath.Join(t.TempDir(), "app")
	writeFiles(t, source, map[string]string{"README.md": "how to run this stack\n"})

	folder, err := OpenProjectFolder(ctx, c, source)
	if err != nil {
		t.Fatal(err)
	}
	defer folder.Close()
	var archive bytes.Buffer
	if _, err := folder.Tar(ctx, []string{"README.md"}, &archive, 1<<20); err != nil {
		t.Fatal(err)
	}

	gone := filepath.Join(stacks, "app")
	if _, err := RestoreProjectFolder(ctx, c, gone, "", &archive); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(gone, "README.md")); string(got) != "how to run this stack\n" {
		t.Errorf("a folder that was gone must come back with its files, got %q", got)
	}
	if beside := entryNames(t, stacks); !slices.Equal(beside, []string{"app", "neighbour"}) {
		t.Errorf("the folder that holds the projects now holds %v", beside)
	}
	if got, _ := os.ReadFile(filepath.Join(stacks, neighboursFile)); string(got) != "services: {}\n" {
		t.Errorf("the project beside it was changed: %q", got)
	}
}

// Reading a project must never create its folder.
func TestOpenProjectFolderRefusesAMissingFolder(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	missing := filepath.Join(t.TempDir(), "gone", "stack")
	if folder, err := OpenProjectFolder(ctx, c, missing); err == nil {
		folder.Close()
		t.Fatal("a missing folder must be refused")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("the attempt created the folder it was reading: %v", err)
	}
}

// A cross-host restore brought the project's files back under the uid they had
// on the source machine, which named another user on the target. The files it
// adds go to the owner it is given; a file already there keeps its own.
func TestRestoredProjectFilesGoToTheOwnerTheyAreGiven(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	source := filepath.Join(t.TempDir(), "app")
	writeFiles(t, source, map[string]string{"README.md": "how to run this stack\n", "scripts/start.sh": "#!/bin/sh\n"})
	folder, err := OpenProjectFolder(ctx, c, source)
	if err != nil {
		t.Fatal(err)
	}
	defer folder.Close()
	var archive bytes.Buffer
	if _, err := folder.Tar(ctx, []string{"README.md", "scripts", "scripts/start.sh"}, &archive, 1<<20); err != nil {
		t.Fatal(err)
	}

	restored := filepath.Join(t.TempDir(), "app")
	writeFiles(t, restored, map[string]string{"README.md": "the operator's own\n"})
	giveTo(t, filepath.Join(restored, "README.md"), standingUser, standingGroup)
	if _, err := RestoreProjectFolder(ctx, c, restored, fmt.Sprintf("%d:%d", restoreUser, restoreGroup), &archive); err != nil {
		t.Fatal(err)
	}
	owners := map[string]int{
		filepath.Join(restored, "README.md"):        standingUser,
		filepath.Join(restored, "scripts"):          restoreUser,
		filepath.Join(restored, "scripts/start.sh"): restoreUser,
	}
	for path, want := range owners {
		if got := userOf(t, path); got != want {
			t.Errorf("%s is owned by user %d, want %d", path, got, want)
		}
	}
}
