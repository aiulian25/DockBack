package dockercli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	// standingUser and standingGroup own a stack folder that is already there.
	standingUser  = 4300
	standingGroup = 4301
	// restoreUser and restoreGroup are who a restore is made for.
	restoreUser  = 5151
	restoreGroup = 5152
)

// A restore lays a stack folder down by one rule for every file: identical is
// left alone, different is renamed aside and never overwritten, and every file
// is private from the first byte, because the operator's own compose file can
// hold passwords.
func TestStackFolderConvergesAndNeverOverwrites(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	stackDir := filepath.Join(t.TempDir(), "mystack")
	owner := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	original := []byte("services: {app: {image: alpine, environment: {PASSWORD: inline}}}\n")
	env := []byte("TOKEN=abc\n")
	beside := []NamedFile{{Name: "docker-compose.dockback.yml", Content: []byte("services: {rebuilt: {}}\n")}}

	if _, err := ReconstructStackDirWithEnv(ctx, c, stackDir, "docker-compose.yml", original, env, owner, ReplaceExisting, beside...); err != nil {
		t.Fatalf("first write: %v", err)
	}
	for name, want := range map[string]string{
		"docker-compose.yml":          string(original),
		".env":                        string(env),
		"docker-compose.dockback.yml": "services: {rebuilt: {}}\n",
	} {
		p := filepath.Join(stackDir, name)
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("reading %s: %v", name, err)
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
		if info, _ := os.Stat(p); info.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %o, want 600", name, info.Mode().Perm())
		}
	}

	again, err := ReconstructStackDirWithEnv(ctx, c, stackDir, "docker-compose.yml", original, env, owner, ReplaceExisting, beside...)
	if err != nil {
		t.Fatalf("second write: %v", err)
	}
	if !again.Unchanged || len(again.BesideDisplaced) != 0 || again.EnvDisplaced != "" {
		t.Errorf("an identical re-run must change nothing, got %+v", again)
	}

	edited := []byte("services: {hand-edited: {}}\n")
	if err := os.WriteFile(filepath.Join(stackDir, "docker-compose.dockback.yml"), edited, 0o600); err != nil {
		t.Fatal(err)
	}
	third, err := ReconstructStackDirWithEnv(ctx, c, stackDir, "docker-compose.yml", original, env, owner, ReplaceExisting, beside...)
	if err != nil {
		t.Fatalf("third write: %v", err)
	}
	if len(third.BesideDisplaced) != 1 {
		t.Fatalf("a different file in the way must be renamed aside, got %+v", third)
	}
	kept, err := os.ReadFile(third.BesideDisplaced[0])
	if err != nil || string(kept) != string(edited) {
		t.Errorf("the file that was in the way must survive intact as %s: %q, %v", third.BesideDisplaced[0], kept, err)
	}
	if got, _ := os.ReadFile(filepath.Join(stackDir, "docker-compose.dockback.yml")); string(got) != "services: {rebuilt: {}}\n" {
		t.Errorf("the new file must take the name, got %q", got)
	}
}

// Step 15: with no valid compose file to place, the folder gets its .env and
// the files beside, and whatever compose file is already there stays untouched.
func TestStackFolderWithoutAComposeFileLeavesTheExistingOne(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	stackDir := filepath.Join(t.TempDir(), "mystack")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mine := []byte("services: {mine: {image: alpine}}\n")
	if err := os.WriteFile(filepath.Join(stackDir, "docker-compose.yml"), mine, 0o644); err != nil {
		t.Fatal(err)
	}
	owner := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	res, err := ReconstructStackDirWithEnv(ctx, c, stackDir, "docker-compose.yml", nil, []byte("TOKEN=abc\n"), owner, ReplaceExisting,
		NamedFile{Name: "docker-compose.dockback.yml", Content: []byte("services: broken\n")})
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != "" || res.Displaced != "" {
		t.Errorf("no compose file may be written or displaced: %+v", res)
	}
	if got, _ := os.ReadFile(filepath.Join(stackDir, "docker-compose.yml")); string(got) != string(mine) {
		t.Errorf("the operator's compose file must stay as it is, got %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(stackDir, "docker-compose.dockback.yml")); string(got) != "services: broken\n" {
		t.Errorf("the rejected reconstruction goes beside: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(stackDir, ".env")); string(got) != "TOKEN=abc\n" {
		t.Errorf("the .env still lands: %q", got)
	}
}

// A files-only restore promises that nothing existing changes. Every file already
// in the folder must keep its bytes, its name and its mode; only what is missing
// is written.
func TestKeepExistingChangesNothingThatIsThere(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	stackDir := filepath.Join(t.TempDir(), "mystack")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const operatorMode = 0o644
	theirs := map[string]string{
		"compose.yaml":                "services: {edited-since: {image: alpine}}\n",
		".env":                        "APP_MODE=staging\n",
		"docker-compose.dockback.yml": "services: {hand-edited: {}}\n",
	}
	for name, body := range theirs {
		if err := os.WriteFile(filepath.Join(stackDir, name), []byte(body), operatorMode); err != nil {
			t.Fatal(err)
		}
	}
	owner := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	const missingName = "notes.original-from-backup"
	res, err := ReconstructStackDirWithEnv(ctx, c, stackDir, "docker-compose.yml",
		[]byte("services: {from-backup: {image: alpine}}\n"), []byte("APP_MODE=production\n"), owner, KeepExisting,
		NamedFile{Name: "docker-compose.dockback.yml", Content: []byte("services: {rebuilt: {}}\n")},
		NamedFile{Name: missingName, Content: []byte("restored\n")})
	if err != nil {
		t.Fatal(err)
	}

	for name, body := range theirs {
		p := filepath.Join(stackDir, name)
		if got, _ := os.ReadFile(p); string(got) != body {
			t.Errorf("%s was changed to %q", name, got)
		}
		if info, _ := os.Stat(p); info.Mode().Perm() != operatorMode {
			t.Errorf("%s had its mode changed to %o", name, info.Mode().Perm())
		}
	}
	if got, _ := os.ReadFile(filepath.Join(stackDir, missingName)); string(got) != "restored\n" {
		t.Errorf("the missing file was not written: %q", got)
	}
	if _, err := os.Stat(filepath.Join(stackDir, "docker-compose.yml")); !os.IsNotExist(err) {
		t.Errorf("a second compose file was added beside the one Compose reads: %v", err)
	}
	if displaced, _ := filepath.Glob(filepath.Join(stackDir, "*"+displacedSuffix+"*")); len(displaced) != 0 {
		t.Errorf("files were renamed aside: %v", displaced)
	}

	// What the result says.
	if len(res.Kept) != len(theirs) || len(res.Failed) != 0 {
		t.Errorf("want the %d existing files kept and none failed, got kept %v, failed %v", len(theirs), res.Kept, res.Failed)
	}
}

// A symlink at a name DockBack writes must never be written through, and the file
// that could not be written must be named, not skipped in silence.
func TestAWriteNeverFollowsASymlinkAtTheName(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	parent := t.TempDir()
	stackDir := filepath.Join(parent, "mystack")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const besideName = "docker-compose.dockback.yml"
	if err := os.Symlink("../escape", filepath.Join(stackDir, besideName)); err != nil {
		t.Fatal(err)
	}
	owner := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	res, err := ReconstructStackDirWithEnv(ctx, c, stackDir, "docker-compose.yml",
		[]byte("services: {app: {image: alpine}}\n"), nil, owner, ReplaceExisting,
		NamedFile{Name: besideName, Content: []byte("services: {rebuilt: {}}\n")})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := os.Lstat(filepath.Join(parent, "escape")); !os.IsNotExist(err) {
		t.Errorf("the write followed the symlink out of the stack folder: %v", err)
	}

	// What the result says.
	if len(res.Failed) != 1 || !strings.Contains(res.Failed[0], besideName) {
		t.Errorf("the file that could not be written must be named, got %v", res.Failed)
	}
}

// SP-4: the helper that rebuilds a stack folder is given that folder, and can no
// longer read who owns the folder above it. A folder Docker had to make goes to
// who the restore is made for, whoever owns the folder above; one that is there
// keeps its own owner; and the stack beside them is not touched.
func TestARebuiltStackFolderIsOwnedByItsOwnRuleNotByTheFolderAboveIt(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	stacks := t.TempDir()
	const composeName, neighboursFile = "docker-compose.yml", "neighbour/docker-compose.yml"
	writeFiles(t, stacks, map[string]string{neighboursFile: "services: {}\n", "standing/notes.txt": "mine\n"})
	gone, standing := filepath.Join(stacks, "app"), filepath.Join(stacks, "standing")
	giveTo(t, stacks, otherUser, otherGroup)
	giveTo(t, standing, standingUser, standingGroup)
	madeFor := fmt.Sprintf("%d:%d", restoreUser, restoreGroup)

	for _, stackDir := range []string{gone, standing} {
		res, err := ReconstructStackDirWithEnv(ctx, c, stackDir, composeName, []byte("services: {app: {image: alpine}}\n"), nil, madeFor, ReplaceExisting)
		if err != nil {
			t.Fatalf("%s: %v", stackDir, err)
		}
		if res.Dir != stackDir || res.Path != filepath.Join(stackDir, composeName) {
			t.Errorf("%s: the result names %s and %s", stackDir, res.Dir, res.Path)
		}
	}
	owners := map[string]int{
		gone:                                  restoreUser,
		filepath.Join(gone, composeName):      restoreUser,
		standing:                              standingUser,
		filepath.Join(standing, composeName):  standingUser,
		filepath.Join(standing, "notes.txt"):  os.Getuid(),
		stacks:                                otherUser,
		filepath.Join(stacks, neighboursFile): os.Getuid(),
	}
	for path, want := range owners {
		if got := userOf(t, path); got != want {
			t.Errorf("%s is owned by user %d, want %d", path, got, want)
		}
	}
	if beside := entryNames(t, stacks); !slices.Equal(beside, []string{"app", "neighbour", "standing"}) {
		t.Errorf("the folder that holds the stacks now holds %v", beside)
	}
	if got, _ := os.ReadFile(filepath.Join(stacks, neighboursFile)); string(got) != "services: {}\n" {
		t.Errorf("the stack beside it was changed: %q", got)
	}
}

const ownComposeName = "deploy.yml"

func stackFileHolds(t *testing.T, stackDir, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(stackDir, name))
	if err != nil {
		t.Fatalf("reading %s: %v", name, err)
	}
	if string(got) != want {
		t.Fatalf("%s holds %q, want %q", name, got, want)
	}
}

func displacedCopies(t *testing.T, stackDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(stackDir)
	if err != nil {
		t.Fatal(err)
	}
	var copies []string
	for _, entry := range entries {
		if strings.Contains(entry.Name(), displacedSuffix) {
			copies = append(copies, entry.Name())
		}
	}
	return copies
}

// A stack deployed from a compose file with a name of its own (-f deploy.yml)
// is restored by the same rules as one with a standard name. The second run
// used to try a fresh write over the file the first run made and fail.
func TestAStackWithItsOwnComposeNameConvergesOnRerun(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	stackDir := filepath.Join(t.TempDir(), "ownname")
	owner := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	recorded := []byte("services: {app: {image: alpine}}\n")

	first, err := ReconstructStackDirWithEnv(ctx, c, stackDir, ownComposeName, recorded, nil, owner, ReplaceExisting)
	if err != nil {
		t.Fatalf("first write: %v", err)
	}
	if first.Unchanged || filepath.Base(first.Path) != ownComposeName {
		t.Fatalf("first write: %+v", first)
	}
	stackFileHolds(t, stackDir, ownComposeName, string(recorded))

	for attempt := 2; attempt <= 3; attempt++ {
		again, err := ReconstructStackDirWithEnv(ctx, c, stackDir, ownComposeName, recorded, nil, owner, ReplaceExisting)
		if err != nil {
			t.Fatalf("run %d of an identical restore failed: %v", attempt, err)
		}
		if !again.Unchanged || again.Displaced != "" {
			t.Fatalf("run %d must change nothing, got %+v", attempt, again)
		}
	}
	if copies := displacedCopies(t, stackDir); len(copies) != 0 {
		t.Fatalf("identical reruns left copies behind: %v", copies)
	}
}

func TestAChangedFileUnderItsOwnNameFollowsTheWritePolicy(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	owner := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	recorded := "services: {app: {image: alpine}}\n"
	edited := "services: {app: {image: alpine, restart: always}}\n"
	stackWithAnEditedFile := func(name string) string {
		stackDir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(stackDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stackDir, ownComposeName), []byte(edited), 0o600); err != nil {
			t.Fatal(err)
		}
		return stackDir
	}

	replaced := stackWithAnEditedFile("replace")
	result, err := ReconstructStackDirWithEnv(ctx, c, replaced, ownComposeName, []byte(recorded), nil, owner, ReplaceExisting)
	if err != nil {
		t.Fatalf("a full restore over a changed file: %v", err)
	}
	stackFileHolds(t, replaced, ownComposeName, recorded)
	copies := displacedCopies(t, replaced)
	if result.Displaced == "" || len(copies) != 1 {
		t.Fatalf("the changed file must be renamed aside once, got %+v and %v", result, copies)
	}
	stackFileHolds(t, replaced, copies[0], edited)

	kept := stackWithAnEditedFile("keep")
	result, err = ReconstructStackDirWithEnv(ctx, c, kept, ownComposeName, []byte(recorded), nil, owner, KeepExisting)
	if err != nil {
		t.Fatalf("a files-only restore beside a changed file: %v", err)
	}
	stackFileHolds(t, kept, ownComposeName, edited)
	if !slices.Contains(result.Kept, filepath.Join(kept, ownComposeName)) || len(displacedCopies(t, kept)) != 0 {
		t.Fatalf("a files-only restore must leave the file and say it kept it, got %+v", result)
	}
}

// Two compose files in one folder: the restore still writes the one the stack
// runs from, and says which one a plain `docker compose` would read instead.
func TestAFolderWithTwoComposeFilesNamesTheOneComposeReads(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	owner := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	recorded := []byte("services: {app: {image: alpine}}\n")
	cases := []struct {
		folder, recordedName, otherName string
	}{
		{"ownandstandard", ownComposeName, "docker-compose.yml"},
		{"twostandard", "docker-compose.yml", "compose.yaml"},
	}
	for _, tc := range cases {
		stackDir := filepath.Join(t.TempDir(), tc.folder)
		if err := os.MkdirAll(stackDir, 0o750); err != nil {
			t.Fatal(err)
		}
		other := "services: {other: {image: busybox}}\n"
		if err := os.WriteFile(filepath.Join(stackDir, tc.otherName), []byte(other), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stackDir, tc.recordedName), recorded, 0o600); err != nil {
			t.Fatal(err)
		}

		result, err := ReconstructStackDirWithEnv(ctx, c, stackDir, tc.recordedName, recorded, nil, owner, ReplaceExisting)

		if err != nil {
			t.Fatalf("%s: %v", tc.folder, err)
		}
		if !result.Unchanged || filepath.Base(result.Path) != tc.recordedName {
			t.Fatalf("%s: the recorded file is identical and must be left, got %+v", tc.folder, result)
		}
		if result.PlainComposeReads != filepath.Join(stackDir, tc.otherName) {
			t.Fatalf("%s: a plain docker compose reads %s; reported %q", tc.folder, tc.otherName, result.PlainComposeReads)
		}
		stackFileHolds(t, stackDir, tc.otherName, other)
	}
}
