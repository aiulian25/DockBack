package dockercli

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/versions"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
)

// SP-6, as the daemon has it: a container that mounts the Docker socket and
// the host's root is backed up and restored by helpers that are given its own
// volume and folder, and neither of those two.

const (
	holdersCommand         = "sleep"
	holdersLife            = "300"
	holderTestTimeout      = 5 * time.Minute
	rootOfTheHelper        = "0:0"
	whereTheHostsRootLies  = "/host"
	nameOfTheDatabase      = "app.db"
	nameOfTheSettings      = "app.conf"
	nameOfTheProbe         = "probe"
	suffixOfTheCopyAside   = ".aside"
	folderThatIsEmptied    = "emptied"
	contentOfTheSettings   = "restored settings\n"
	bytesAfterTheMagic     = 200
	plantedPrefix          = "dockback-test-planted-"
	plantedFile            = "file"
	folderTheImageFills    = "/etc/apk"
	firstPartOfTheVolume   = "tenants/one"
	fileOfTheFirstPart     = "mine"
	fileOfTheSecondPart    = "tenants/two/theirs"
	whereTheSeedLies       = "/seed"
	volumeNameLayout       = "150405.000000"
	volumePrefixOfTheTests = "dockback-test-holder-"
	// apiThatMountsPartOfAVolume is the first version of the daemon's API that
	// takes a part of a volume as a mount.
	apiThatMountsPartOfAVolume = "1.45"
	// reachesTheDaemonScript prints each way to the daemon or to the host's
	// root that the helper running it has.
	reachesTheDaemonScript = `for way in /var/run/docker.sock /run/docker.sock /host; do if [ -e "$way" ]; then echo "$way"; fi; done`
	// writeProbeScript tries to write the volume and the folder, and prints
	// which of them it could.
	writeProbeScript = `for where in /data /config; do if touch "$where/` + nameOfTheProbe + `" 2>/dev/null; then echo "$where"; fi; done`
)

// contentOfTheDatabase opens as a SQLite database does, which is all the
// helpers that look for one read.
var contentOfTheDatabase = sqliteMagic + "\x00" + strings.Repeat("d", bytesAfterTheMagic)

// testVolume makes a volume the test removes, and returns its name and where
// the daemon keeps it.
func testVolume(ctx context.Context, t *testing.T, c *client.Client) (name, store string) {
	t.Helper()
	name = volumePrefixOfTheTests + time.Now().Format(volumeNameLayout)
	made, err := c.VolumeCreate(ctx, volume.CreateOptions{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.VolumeRemove(context.Background(), name, true) })
	return name, made.Mountpoint
}

// startedContainer starts a container of the helper's image that the test
// removes. A daemon that refuses it is the caller's to judge.
func startedContainer(ctx context.Context, t *testing.T, c *client.Client, hostConfig *container.HostConfig) (string, error) {
	t.Helper()
	if err := ensureSidecar(ctx, c); err != nil {
		t.Fatal(err)
	}
	made, err := c.ContainerCreate(ctx, &container.Config{Image: sidecarRef(), Cmd: []string{holdersCommand, holdersLife}}, hostConfig, nil, nil, "")
	if err != nil {
		return "", err
	}
	t.Cleanup(func() { removeContainer(c, made.ID) })
	return made.ID, c.ContainerStart(ctx, made.ID, container.StartOptions{})
}

// socketOfTheDaemonReadOnly is the bind that makes a container one that holds
// the daemon.
func socketOfTheDaemonReadOnly() string {
	return strings.Join([]string{DaemonSocketPath, DaemonSocketPath, mountModeReadOnly}, pathSeparatorOfBinds)
}

func sortedBySource(held ...given) []given {
	slices.SortFunc(held, func(a, b given) int { return strings.Compare(a.source, b.source) })
	return held
}

func drained(stream io.ReadCloser, err error) error {
	if err != nil {
		return err
	}
	_, readErr := io.Copy(io.Discard, stream)
	return errors.Join(readErr, stream.Close())
}

func memberNames(t *testing.T, archive io.Reader) []string {
	t.Helper()
	var names []string
	members := tar.NewReader(archive)
	for {
		header, err := members.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Typeflag == tar.TypeReg {
			names = append(names, header.Name)
		}
	}
	slices.Sort(names)
	return names
}

func TestTheHelpersOfAContainerThatHoldsTheDaemonAreGivenItsOwnMountsOnly(t *testing.T) {
	c := dockerForTest(t)
	skipWithoutTheUsualSocket(t)
	ctx, cancel := context.WithTimeout(context.Background(), holderTestTimeout)
	defer cancel()

	folder := filepath.Join(t.TempDir(), "config")
	writeFiles(t, folder, map[string]string{nameOfTheSettings: "settings as they were\n"})
	volumeName, volumeStore := testVolume(ctx, t, c)
	holder, err := startedContainer(ctx, t, c, &container.HostConfig{Binds: []string{
		volumeName + ":" + whereItsVolumeLies,
		folder + ":" + whereItsFolderLies + ":" + mountModeReadOnly,
		socketOfTheDaemonReadOnly(),
		hostRoot + ":" + whereTheHostsRootLies + ":" + mountModeReadOnly,
	}})
	if err != nil {
		t.Fatal(err)
	}

	planted := plantedPrefix + time.Now().Format(volumeNameLayout)
	plantedOnTheHost := filepath.Join(hostRoot, planted)
	t.Cleanup(func() { _ = os.RemoveAll(plantedOnTheHost) })
	database := whereItsVolumeLies + "/" + nameOfTheDatabase
	emptied := whereItsVolumeLies + "/" + folderThatIsEmptied
	volumeEntries := strings.TrimPrefix(whereItsVolumeLies, "/") + "/"
	databaseEntry := volumeEntries + nameOfTheDatabase
	settingsEntry := strings.TrimPrefix(whereItsFolderLies, "/") + "/" + nameOfTheSettings

	readOnly := sortedBySource(given{source: folder}, given{source: volumeStore})
	asTheHolderHasThem := sortedBySource(given{source: folder}, given{source: volumeStore, writable: true})
	writable := sortedBySource(given{source: folder, writable: true}, given{source: volumeStore, writable: true})
	var archived bytes.Buffer
	var reaches, wrote []byte

	work := []struct {
		what  string
		run   func() error
		given []given
	}{
		{"writing one file", func() error {
			return WriteFileToVolume(ctx, c, holder, database, strings.NewReader(contentOfTheDatabase))
		}, writable},
		{"unpacking a restore", func() error {
			return UntarToVolumes(ctx, c, holder, tarOf(t, map[string]string{
				settingsEntry: contentOfTheSettings,
				volumeEntries + folderThatIsEmptied + "/leftover":                                  "leftover\n",
				strings.TrimPrefix(whereTheHostsRootLies, "/") + "/" + planted + "/" + plantedFile: "planted\n",
			}))
		}, writable},
		{"laying a SQLite snapshot back", func() error {
			_, err := OverlaySQLiteRestore(ctx, c, holder, tarOf(t, map[string]string{databaseEntry: contentOfTheDatabase}), []string{database})
			return err
		}, writable},
		{"setting a file aside", func() error {
			return CopyFileAsideInContainer(ctx, c, holder, database, database+suffixOfTheCopyAside)
		}, writable},
		{"deleting what a later backup no longer has", func() error {
			return DeleteVolumePaths(ctx, c, holder, []string{databaseEntry + suffixOfTheCopyAside})
		}, writable},
		{"giving the files their owner", func() error {
			_, err := ChownVolumePaths(ctx, c, holder, []string{whereItsVolumeLies}, os.Getuid(), os.Getgid())
			return err
		}, writable},
		{"emptying a folder of a database", func() error {
			return WipeDir(ctx, c, holder, emptied)
		}, writable},
		{"testing what the application can write", func() error {
			var err error
			wrote, err = CaptureSidecarAs(ctx, c, holder, rootOfTheHelper, []string{"sh", "-c", writeProbeScript})
			return err
		}, asTheHolderHasThem},
		{"running a command that reads", func() error {
			var err error
			reaches, err = CaptureSidecarRO(ctx, c, holder, []string{"sh", "-c", reachesTheDaemonScript})
			return err
		}, readOnly},
		{"archiving the mounts", func() error {
			stream, err := TarVolumesFrom(ctx, c, holder, []string{whereItsVolumeLies, whereItsFolderLies})
			if err != nil {
				return err
			}
			_, readErr := io.Copy(&archived, stream)
			return errors.Join(readErr, stream.Close())
		}, readOnly},
		{"archiving listed entries", func() error {
			return drained(TarVolumeEntries(ctx, c, holder, []string{databaseEntry}))
		}, readOnly},
		{"measuring the mounts", func() error {
			_, _, _, err := MountSizesFrom(ctx, c, holder, []string{whereItsVolumeLies, whereItsFolderLies})
			return err
		}, readOnly},
		{"looking for SQLite databases", func() error {
			found, err := DetectSQLiteFiles(ctx, c, holder, []string{whereItsVolumeLies})
			if err == nil && !slices.Equal(found, []string{database}) {
				err = errors.New("found " + strings.Join(found, " "))
			}
			return err
		}, readOnly},
		{"snapshotting a SQLite database", func() error {
			return drained(SnapshotSQLite(ctx, c, holder, []string{database}))
		}, readOnly},
		{"finding stale folders", func() error {
			_, err := FindStaleDirs(ctx, c, holder, []string{whereItsVolumeLies}, []string{"*.tmp"}, time.Hour)
			return err
		}, readOnly},
		{"reading certificates", func() error {
			_, err := ReadCertificates(ctx, c, holder, []string{whereItsFolderLies})
			return err
		}, readOnly},
		{"reading file modes", func() error {
			_, err := FileModes(ctx, c, holder, []string{database})
			return err
		}, readOnly},
	}
	for _, each := range work {
		var err error
		helpers := helpersMadeDuring(t, c, func() { err = each.run() })
		if err != nil {
			t.Errorf("%s: %v", each.what, err)
			continue
		}
		if len(helpers) != 1 {
			t.Errorf("%s: the daemon showed %d helpers, and one does this work: %v", each.what, len(helpers), helpers)
			continue
		}
		if !slices.Equal(helpers[0], each.given) {
			t.Errorf("%s: the helper was given %v, want %v", each.what, helpers[0], each.given)
		}
	}

	if got := strings.Fields(string(reaches)); len(got) != 0 {
		t.Errorf("a helper that reads has %v", got)
	}
	if got := strings.Fields(string(wrote)); !slices.Equal(got, []string{whereItsVolumeLies}) {
		t.Errorf("the write test could write %v, want the volume alone: the container has its folder read-only", got)
	}
	// What the writing helpers left is what a reading helper archives: the
	// settings and the database, the write test's probe, and neither the copy
	// that was deleted nor the folder that was emptied.
	if got, want := memberNames(t, &archived), []string{settingsEntry, databaseEntry, volumeEntries + nameOfTheProbe}; !slices.Equal(got, want) {
		t.Errorf("the archive holds %v, want %v", got, want)
	}
	// The restore wrote the settings into a folder the container has read-only,
	// and wrote nothing into the host through the container's mount of its root.
	if got, _ := os.ReadFile(filepath.Join(folder, nameOfTheSettings)); string(got) != contentOfTheSettings {
		t.Errorf("the settings came back as %q", got)
	}
	if _, err := os.Lstat(plantedOnTheHost); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the restore wrote %s on the host, through the container's mount of its root (%v)", plantedOnTheHost, err)
	}
}

// The folder the socket lies in, mounted inside a mount that is backed up. A
// backup's walk of the outer mount holds nothing of that folder: not when a
// helper makes it, which is not given the folder, and not when the daemon's own
// archive makes it, which walks into the folder and is read without it.
func TestAFolderOfTheSocketInsideAMountIsInNoArchiveOfThatMount(t *testing.T) {
	c := dockerForTest(t)
	skipWithoutTheUsualSocket(t)
	ctx, cancel := context.WithTimeout(context.Background(), holderTestTimeout)
	defer cancel()

	volumeName, _ := testVolume(ctx, t, c)
	target, err := startedContainer(ctx, t, c, &container.HostConfig{Binds: []string{
		volumeName + pathSeparatorOfBinds + whereItsVolumeLies,
		strings.Join([]string{folderTheSocketLiesIn, whereTheFolderInsideLies, mountModeReadOnly}, pathSeparatorOfBinds),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := UntarToVolumes(ctx, c, target, tarOf(t, map[string]string{entryInItsVolume: contentOfAnyEntry})); err != nil {
		t.Fatal(err)
	}
	ofTheFolder, _, err := c.CopyFromContainer(ctx, target, whereTheFolderInsideLies)
	if err != nil {
		t.Fatal(err)
	}
	filesOfTheHost := memberNames(t, ofTheFolder)
	_ = ofTheFolder.Close()
	if len(filesOfTheHost) == 0 {
		t.Skipf("%s of this host holds no file, so there is nothing an archive could wrongly hold", folderTheSocketLiesIn)
	}

	outerMount := []string{whereItsVolumeLies}
	archives := map[string]func() (io.ReadCloser, error){
		aHelpersArchiveOfAMount:   func() (io.ReadCloser, error) { return TarVolumesExcluding(ctx, c, target, outerMount, nil) },
		theDaemonsArchiveOfAMount: func() (io.ReadCloser, error) { return TarViaArchiveAPI(ctx, c, target, outerMount, nil) },
	}
	for name, read := range archives {
		archive, err := read()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got, want := memberNames(t, archive), []string{entryInItsVolume}; !slices.Equal(got, want) {
			t.Errorf("%s of %s holds %v, want %v", name, whereItsVolumeLies, got, want)
		}
		_ = archive.Close()
	}
}

// A volume given to a container by its name is filled by the daemon, while it
// is empty, with what the container's image has at that place. --volumes-from
// never did that, and a helper that reads a backup's data must not change it.
func TestAHelperThatReadsCopiesNothingIntoAnEmptyVolume(t *testing.T) {
	c := dockerForTest(t)
	skipWithoutTheUsualSocket(t)
	ctx, cancel := context.WithTimeout(context.Background(), holderTestTimeout)
	defer cancel()

	withoutTheVolume, err := startedContainer(ctx, t, c, &container.HostConfig{Binds: []string{socketOfTheDaemonReadOnly()}})
	if err != nil {
		t.Fatal(err)
	}
	listing := []string{"ls", "-A", folderTheImageFills}
	ofTheImage, err := CaptureSidecarRO(ctx, c, withoutTheVolume, listing)
	if err != nil {
		t.Fatal(err)
	}
	if len(strings.Fields(string(ofTheImage))) == 0 {
		t.Skipf("the helper's image has nothing at %s to fill a volume with", folderTheImageFills)
	}

	volumeName, _ := testVolume(ctx, t, c)
	holder, err := startedContainer(ctx, t, c, &container.HostConfig{
		Binds: []string{socketOfTheDaemonReadOnly()},
		Mounts: []mount.Mount{{
			Type: mount.TypeVolume, Source: volumeName, Target: folderTheImageFills,
			VolumeOptions: &mount.VolumeOptions{NoCopy: true},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]func() ([]byte, error){
		"a helper that reads": func() ([]byte, error) { return CaptureSidecarRO(ctx, c, holder, listing) },
		"the write test":      func() ([]byte, error) { return CaptureSidecarAs(ctx, c, holder, rootOfTheHelper, listing) },
	}
	for who, look := range seen {
		listed, err := look()
		if err != nil {
			t.Fatalf("%s: %v", who, err)
		}
		if got := strings.Fields(string(listed)); len(got) != 0 {
			t.Errorf("%s found the empty volume filled with %v", who, got)
		}
	}
}

// A container may mount a part of a volume. Its helpers see that part where
// the container has it, and not the whole volume.
func TestAHelperOfAPartOfAVolumeSeesThatPart(t *testing.T) {
	c := dockerForTest(t)
	skipWithoutTheUsualSocket(t)
	ctx, cancel := context.WithTimeout(context.Background(), holderTestTimeout)
	defer cancel()

	daemon, err := c.ServerVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if versions.LessThan(daemon.APIVersion, apiThatMountsPartOfAVolume) {
		t.Skipf("this daemon's API is %s, and a part of a volume is mounted from %s on", daemon.APIVersion, apiThatMountsPartOfAVolume)
	}
	volumeName, _ := testVolume(ctx, t, c)
	seeder, err := startedContainer(ctx, t, c, &container.HostConfig{Binds: []string{volumeName + ":" + whereTheSeedLies}})
	if err != nil {
		t.Fatal(err)
	}
	seed := strings.TrimPrefix(whereTheSeedLies, "/") + "/"
	if err := UntarToVolumes(ctx, c, seeder, tarOf(t, map[string]string{
		seed + firstPartOfTheVolume + "/" + fileOfTheFirstPart: "mine\n",
		seed + fileOfTheSecondPart:                             "theirs\n",
	})); err != nil {
		t.Fatal(err)
	}

	holder, err := startedContainer(ctx, t, c, &container.HostConfig{
		Binds: []string{socketOfTheDaemonReadOnly()},
		Mounts: []mount.Mount{{
			Type: mount.TypeVolume, Source: volumeName, Target: whereItsVolumeLies,
			VolumeOptions: &mount.VolumeOptions{Subpath: firstPartOfTheVolume},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := TarVolumesFrom(ctx, c, holder, []string{whereItsVolumeLies})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	want := []string{strings.TrimPrefix(whereItsVolumeLies, "/") + "/" + fileOfTheFirstPart}
	if got := memberNames(t, stream); !slices.Equal(got, want) {
		t.Errorf("the archive of the part holds %v, want %v", got, want)
	}
}
