package dockercli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
)

// SP-4, against a real daemon: each helper answers from the one path it is
// given, and a question about a path the host has not creates nothing.

const (
	// otherUser and otherGroup own what these tests make private, so that
	// reading it takes a privilege and not just being root.
	otherUser  = 4242
	otherGroup = 4243
	// roundingOfDF is how far a size read through df -Pk may be from the
	// filesystem's own figure: df counts in whole kibibytes.
	roundingOfDF                  = 1 << 20
	privateFileMode   os.FileMode = 0o600
	privateFolderMode os.FileMode = 0o700
	recordedDataMode  os.FileMode = 0o750
	// daemonFolderMode is what the daemon gives a bind source it creates.
	daemonFolderMode os.FileMode = 0o755
	octal                        = 8
)

func octalMode(mode os.FileMode) string { return strconv.FormatUint(uint64(mode), octal) }

// giveTo makes path another user's.
func giveTo(t *testing.T, path string, user, group int) {
	t.Helper()
	if os.Getuid() != 0 {
		t.Skip("making a file another user's takes root, which the isolated host's tests run as")
	}
	if err := os.Chown(path, user, group); err != nil {
		t.Fatal(err)
	}
}

// makePrivate gives path to another user and closes it to everyone else.
func makePrivate(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	giveTo(t, path, otherUser, otherGroup)
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func userOf(t *testing.T, path string) int {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return int(info.Sys().(*syscall.Stat_t).Uid)
}

func totalBytesOf(t *testing.T, path string) int64 {
	t.Helper()
	var filesystem syscall.Statfs_t
	if err := syscall.Statfs(path, &filesystem); err != nil {
		t.Fatal(err)
	}
	return int64(filesystem.Blocks) * int64(filesystem.Bsize)
}

func near(got, want int64) bool {
	return got > want-roundingOfDF && got < want+roundingOfDF
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("%s was created by a helper that only asked about it (%v)", path, err)
	}
}

func TestTheProbeTellsWhatTheHostHasAndCreatesNothing(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	host := t.TempDir()
	writeFiles(t, host, map[string]string{"app/data/file.txt": "data\n", "app/secret.key": "key\n", "app/private/inner.txt": "inner\n"})
	folder, file, private := filepath.Join(host, "app/data"), filepath.Join(host, "app/secret.key"), filepath.Join(host, "app/private")
	gone, alsoGone := filepath.Join(host, "gone/deeper"), filepath.Join(host, "app/not here")
	makePrivate(t, file, privateFileMode)
	makePrivate(t, private, privateFolderMode)

	kinds, err := ProbeHostPaths(ctx, c, []string{gone, folder, file, alsoGone, private, "named-volume"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]HostPathKind{
		gone: HostPathMissing, alsoGone: HostPathMissing,
		folder: HostPathDir, private: HostPathDir, file: HostPathFile,
	}
	for path, kind := range want {
		if kinds[path] != kind {
			t.Errorf("%s: got %q, want %q", path, kinds[path], kind)
		}
	}
	if len(kinds) != len(want) {
		t.Errorf("got %d verdicts, want %d: %v", len(kinds), len(want), kinds)
	}
	mustNotExist(t, filepath.Join(host, "gone"))
	mustNotExist(t, alsoGone)

	none, err := ProbeHostPaths(ctx, c, []string{gone, alsoGone})
	if err != nil || none[gone] != HostPathMissing || none[alsoGone] != HostPathMissing {
		t.Errorf("a host that has none of the paths: %v, %v", none, err)
	}
	mustNotExist(t, filepath.Join(host, "gone"))
}

// What the daemon says a looking helper was given, and what the kernel lets it
// do with it: it is nobody, holds no capability, and so cannot open what the
// folder's owner closed.
func TestALookingHelperIsGivenOnlyWhatWasAskedAndCannotReadWhatIsPrivate(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	host := t.TempDir()
	writeFiles(t, host, map[string]string{"app/secret.key": "key\n", "app/readme.txt": "public\n", "beside/other.txt": "other\n"})
	given := filepath.Join(host, "app")
	makePrivate(t, filepath.Join(given, "secret.key"), privateFileMode)
	if err := ensureSidecar(ctx, c); err != nil {
		t.Fatal(err)
	}

	id, _, missing, err := createGivenOnly(ctx, lookerCreator(c), hostLooksFor([]string{given, filepath.Join(host, "gone")}))
	if err != nil || id == "" || len(missing) != 1 {
		t.Fatalf("id %q, missing %v, error %v", id, missing, err)
	}
	defer removeContainer(c, id)
	helper, err := c.ContainerInspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(helper.Mounts) != 1 || helper.Mounts[0].Source != given || helper.Mounts[0].RW {
		t.Errorf("the helper was given %+v", helper.Mounts)
	}
	if helper.Config.User != hostLookUser || len(helper.HostConfig.CapAdd) != 0 || !slices.Equal([]string(helper.HostConfig.CapDrop), []string{"ALL"}) {
		t.Errorf("user %q, capabilities added %v, dropped %v", helper.Config.User, helper.HostConfig.CapAdd, helper.HostConfig.CapDrop)
	}
	if string(helper.HostConfig.NetworkMode) != helperNetwork {
		t.Errorf("network %q", helper.HostConfig.NetworkMode)
	}

	if err := c.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	mounted := hostLookFirst
	if out, err := ExecCapture(ctx, c, id, []string{"cat", mounted + "/readme.txt"}); err != nil || string(out) != "public\n" {
		t.Errorf("what every user of the host may read: %q, %v", out, err)
	}
	if out, err := ExecCapture(ctx, c, id, []string{"cat", mounted + "/secret.key"}); err == nil {
		t.Errorf("the helper read a file its owner closed to others: %q", out)
	}
	if _, err := ExecCapture(ctx, c, id, []string{"sh", "-c", ": > " + mounted + "/written.txt"}); err == nil {
		t.Error("the helper wrote into what it was given to look at")
	}
	mustNotExist(t, filepath.Join(given, "written.txt"))
	status, err := ExecCapture(ctx, c, id, []string{"grep", "-E", "^(CapEff|CapPrm|CapBnd):", "/proc/self/status"})
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(status)), "\n") {
		if set := strings.TrimSpace(line[strings.Index(line, ":")+1:]); strings.Trim(set, "0") != "" {
			t.Errorf("the kernel shows a capability: %s", line)
		}
	}
}

func TestFreeSpaceIsReadFromTheFolderAndFromAboveOneTheHostHasNot(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	host := t.TempDir()
	makePrivate(t, host, privateFolderMode)
	total := totalBytesOf(t, host)

	for _, asked := range []string{host, filepath.Join(host, "not/there/yet")} {
		usage, err := FSFreeBytes(ctx, c, asked)
		if err != nil {
			t.Fatalf("%s: %v", asked, err)
		}
		if !near(usage.TotalBytes, total) || usage.FreeBytes <= 0 || usage.FreeBytes > usage.TotalBytes || usage.Filesystem == "" {
			t.Errorf("%s: %+v, and the filesystem holds %d bytes", asked, usage, total)
		}
	}
	mustNotExist(t, filepath.Join(host, "not"))
}

func TestTheDaemonsOwnStoreIsMeasuredWithNothingOfTheHost(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	root, err := DockerRootDir(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); err != nil {
		t.Skipf("the daemon's data root %s is not on this machine: %v", root, err)
	}

	usage, err := DaemonStoreFreeBytes(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if total := totalBytesOf(t, root); !near(usage.TotalBytes, total) || usage.FreeBytes <= 0 {
		t.Errorf("%+v, and the filesystem of %s holds %d bytes", usage, root, total)
	}
}

func TestAHostFileIsReadByItselfAndAStaleOneCreatesNothing(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	host := t.TempDir()
	const content = "TOKEN=abc\n"
	writeFiles(t, host, map[string]string{"stack/.env": content})
	env := filepath.Join(host, "stack/.env")
	makePrivate(t, env, privateFileMode)

	got, err := ReadHostFile(ctx, c, env, MaxComposeFetchBytes)
	if err != nil || string(got) != content {
		t.Errorf("read %q, %v", got, err)
	}
	if _, err := ReadHostFile(ctx, c, env, int64(len(content))-1); err == nil {
		t.Error("a file over the cap must be refused, not cut short")
	}

	stale := filepath.Join(host, "moved/docker-compose.yml")
	_, err = ReadHostFile(ctx, c, stale, MaxComposeFetchBytes)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "no such file") {
		t.Errorf("a file the host has not must come back in the words callers match on, got %v", err)
	}
	mustNotExist(t, filepath.Join(host, "moved"))
}

// A missing directory is made as itself, with its owner and mode, and a missing
// file in the folder it belongs in. The folder beside them is not touched.
func TestMissingBindSourcesAreCreatedWithoutReachingBesideThem(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	host := t.TempDir()
	writeFiles(t, host, map[string]string{"stacks/neighbour/keep.txt": "theirs\n"})
	data, plain, key := filepath.Join(host, "stacks/app/data"), filepath.Join(host, "stacks/app/plain"), filepath.Join(host, "stacks/app/secrets/key")
	owner := fmt.Sprintf("%d:%d", otherUser, otherGroup)

	err := EnsureHostPaths(ctx, c, []HostPathSpec{
		{Path: data, Kind: MountKindDir, Owner: owner, Mode: octalMode(recordedDataMode)},
		{Path: plain, Kind: MountKindDir},
		{Path: key, Kind: MountKindFile, Owner: owner, Mode: octalMode(privateFileMode)},
	})
	if err != nil {
		t.Fatal(err)
	}
	const daemonUser = 0
	made := map[string]struct {
		folder bool
		mode   os.FileMode
		uid    uint32
	}{
		data:  {folder: true, mode: recordedDataMode, uid: otherUser},
		plain: {folder: true, mode: daemonFolderMode, uid: daemonUser},
		key:   {folder: false, mode: privateFileMode, uid: otherUser},
	}
	for path, want := range made {
		info, statErr := os.Stat(path)
		if statErr != nil {
			t.Errorf("%s was not created: %v", path, statErr)
			continue
		}
		uid := info.Sys().(*syscall.Stat_t).Uid
		if info.IsDir() != want.folder || info.Mode().Perm() != want.mode || uid != want.uid {
			t.Errorf("%s: folder %v, mode %o, uid %d; want folder %v, mode %o, uid %d",
				path, info.IsDir(), info.Mode().Perm(), uid, want.folder, want.mode, want.uid)
		}
	}
	if beside := entryNames(t, filepath.Join(host, "stacks")); !slices.Equal(beside, []string{"app", "neighbour"}) {
		t.Errorf("the folder that holds the stacks now holds %v", beside)
	}
	if got, _ := os.ReadFile(filepath.Join(host, "stacks/neighbour/keep.txt")); string(got) != "theirs\n" {
		t.Errorf("the stack beside it was changed: %q", got)
	}
}
