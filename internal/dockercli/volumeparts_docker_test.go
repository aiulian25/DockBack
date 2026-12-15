package dockercli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/versions"
	"github.com/docker/docker/client"
)

// A container that mounts a part of a volume, as the daemon has it. Every
// helper that writes for it writes into that part, and what the volume holds
// beside the part is not touched. A part the volume does not hold is made
// before anything mounts it.

const (
	fileThatIsRestored       = "restored"
	fileThatIsWritten        = "written"
	contentOfTheFirstPart    = "mine\n"
	contentOfTheSecondPart   = "theirs\n"
	contentAtTheVolumesRoot  = "the root's\n"
	contentThatIsRestored    = "restored\n"
	userGivenToThePart       = 4321
	groupGivenToThePart      = 8765
	ownerGivenToThePart      = "4321:8765"
	ownerOfWhatTheSeedMade   = "0:0"
	modeGivenToThePart       = "750"
	modeOfWhatIsMade         = "755"
	formatOfAnOwner          = "%u:%g"
	formatOfAMode            = "%a"
	folderBesideTheParts     = "elsewhere"
	folderTheLinkStandsFor   = "tenants"
	partBehindTheLink        = "elsewhere/one"
	saidOfAFolderInsideAFile = "Not a directory"
	saidOfAPartThatIsMissing = "cannot access path"
)

// skipWhereNoPartOfAVolumeIsMounted skips a test on a daemon that takes no part
// of a volume as a mount.
func skipWhereNoPartOfAVolumeIsMounted(ctx context.Context, t *testing.T, c *client.Client) {
	t.Helper()
	daemon, err := c.ServerVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if versions.LessThan(daemon.APIVersion, apiThatMountsPartOfAVolume) {
		t.Skipf("this daemon's API is %s, and a part of a volume is mounted from %s on", daemon.APIVersion, apiThatMountsPartOfAVolume)
	}
}

// volumeSeenWhole makes a volume and a container that mounts the whole of it,
// to fill it and to look at it with.
func volumeSeenWhole(ctx context.Context, t *testing.T, c *client.Client) (volumeName, whole string) {
	t.Helper()
	skipWhereNoPartOfAVolumeIsMounted(ctx, t, c)
	volumeName, _ = testVolume(ctx, t, c)
	whole, err := startedContainer(ctx, t, c, &container.HostConfig{Binds: []string{volumeName + pathSeparatorOfBinds + whereTheSeedLies}})
	if err != nil {
		t.Fatal(err)
	}
	return volumeName, whole
}

// volumeOfTwoTenants is a volume that holds a file in each of two parts, and at
// its root a file named as the first part's is.
func volumeOfTwoTenants(ctx context.Context, t *testing.T, c *client.Client) (volumeName, whole string) {
	t.Helper()
	volumeName, whole = volumeSeenWhole(ctx, t, c)
	seed := strings.TrimPrefix(whereTheSeedLies, "/") + "/"
	if err := UntarToVolumes(ctx, c, whole, tarOf(t, map[string]string{
		seed + firstPartOfTheVolume + "/" + fileOfTheFirstPart: contentOfTheFirstPart,
		seed + fileOfTheSecondPart:                             contentOfTheSecondPart,
		seed + fileOfTheFirstPart:                              contentAtTheVolumesRoot,
	})); err != nil {
		t.Fatal(err)
	}
	return volumeName, whole
}

// tenantAt starts a container that mounts the first part of the volume at the
// given place, and fills nothing into it.
func tenantAt(ctx context.Context, t *testing.T, c *client.Client, volumeName, destination string) (string, error) {
	t.Helper()
	return startedContainer(ctx, t, c, &container.HostConfig{Mounts: []mount.Mount{{
		Type: mount.TypeVolume, Source: volumeName, Target: destination,
		VolumeOptions: &mount.VolumeOptions{Subpath: firstPartOfTheVolume, NoCopy: true},
	}}})
}

// tenantOf starts a container that mounts the first part of the volume where a
// container keeps its data.
func tenantOf(ctx context.Context, t *testing.T, c *client.Client, volumeName string) string {
	t.Helper()
	tenant, err := tenantAt(ctx, t, c, volumeName, whereItsVolumeLies)
	if err != nil {
		t.Fatal(err)
	}
	return tenant
}

// filesOfTheVolume lists every file the volume holds, named from its root.
func filesOfTheVolume(ctx context.Context, t *testing.T, c *client.Client, whole string) []string {
	t.Helper()
	listed, err := ExecCapture(ctx, c, whole, []string{"find", whereTheSeedLies, "-type", "f"})
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, file := range strings.Fields(string(listed)) {
		files = append(files, strings.TrimPrefix(file, whereTheSeedLies+"/"))
	}
	slices.Sort(files)
	return files
}

// statInTheVolume is what stat says, in that format, of a path of the volume
// named from its root.
func statInTheVolume(ctx context.Context, t *testing.T, c *client.Client, whole, format, name string) string {
	t.Helper()
	said, err := ExecCapture(ctx, c, whole, []string{"stat", "-c", format, whereTheSeedLies + "/" + name})
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(said))
}

// inTheVolume runs a command in the container that mounts the whole volume.
func inTheVolume(ctx context.Context, t *testing.T, c *client.Client, whole string, command ...string) {
	t.Helper()
	if _, err := ExecCapture(ctx, c, whole, command); err != nil {
		t.Fatal(err)
	}
}

func theVolumeHolds(ctx context.Context, t *testing.T, c *client.Client, whole string, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := filesOfTheVolume(ctx, t, c, whole); !slices.Equal(got, want) {
		t.Errorf("the volume holds %v, want %v", got, want)
	}
}

func inTheFirstPart(name string) string { return firstPartOfTheVolume + "/" + name }

func asTheTenantHasIt(name string) string { return whereItsVolumeLies + "/" + name }

func TestARestoreIntoAPartOfAVolumeWritesIntoThatPart(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), holderTestTimeout)
	defer cancel()
	volumeName, whole := volumeOfTwoTenants(ctx, t, c)
	tenant := tenantOf(ctx, t, c, volumeName)

	member := strings.TrimPrefix(asTheTenantHasIt(fileThatIsRestored), "/")
	if err := UntarToVolumes(ctx, c, tenant, tarOf(t, map[string]string{member: contentThatIsRestored})); err != nil {
		t.Fatal(err)
	}
	theVolumeHolds(ctx, t, c, whole, fileOfTheFirstPart, inTheFirstPart(fileOfTheFirstPart), inTheFirstPart(fileThatIsRestored), fileOfTheSecondPart)
}

func TestAFileIsWrittenIntoThePartOfAVolume(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), holderTestTimeout)
	defer cancel()
	volumeName, whole := volumeOfTwoTenants(ctx, t, c)
	tenant := tenantOf(ctx, t, c, volumeName)

	if err := WriteFileToVolume(ctx, c, tenant, asTheTenantHasIt(fileThatIsWritten), strings.NewReader(contentThatIsRestored)); err != nil {
		t.Fatal(err)
	}
	theVolumeHolds(ctx, t, c, whole, fileOfTheFirstPart, inTheFirstPart(fileOfTheFirstPart), inTheFirstPart(fileThatIsWritten), fileOfTheSecondPart)
}

// The file set aside is the tenant's own, and not the one of the same name at
// the volume's root.
func TestAFileIsSetAsideInsideThePartOfAVolume(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), holderTestTimeout)
	defer cancel()
	volumeName, whole := volumeOfTwoTenants(ctx, t, c)
	tenant := tenantOf(ctx, t, c, volumeName)

	aside := fileOfTheFirstPart + suffixOfTheCopyAside
	if err := CopyFileAsideInContainer(ctx, c, tenant, asTheTenantHasIt(fileOfTheFirstPart), asTheTenantHasIt(aside)); err != nil {
		t.Fatal(err)
	}
	theVolumeHolds(ctx, t, c, whole, fileOfTheFirstPart, inTheFirstPart(fileOfTheFirstPart), inTheFirstPart(aside), fileOfTheSecondPart)
	setAside, err := ExecCapture(ctx, c, whole, []string{"cat", whereTheSeedLies + "/" + inTheFirstPart(aside)})
	if err != nil {
		t.Fatal(err)
	}
	if string(setAside) != contentOfTheFirstPart {
		t.Errorf("the file set aside holds %q, want the tenant's own %q", setAside, contentOfTheFirstPart)
	}
}

// What a later backup no longer has is removed from the tenant's part. The
// file of the same name at the volume's root is another's, and stays.
func TestWhatALaterBackupNoLongerHasIsRemovedFromThePartOnly(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), holderTestTimeout)
	defer cancel()
	volumeName, whole := volumeOfTwoTenants(ctx, t, c)
	tenant := tenantOf(ctx, t, c, volumeName)

	gone := strings.TrimPrefix(asTheTenantHasIt(fileOfTheFirstPart), "/")
	if err := DeleteVolumePaths(ctx, c, tenant, []string{gone}); err != nil {
		t.Fatal(err)
	}
	theVolumeHolds(ctx, t, c, whole, fileOfTheFirstPart, fileOfTheSecondPart)
}

func TestAnOwnerIsChangedInsideThePartOfAVolumeOnly(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), holderTestTimeout)
	defer cancel()
	volumeName, whole := volumeOfTwoTenants(ctx, t, c)
	tenant := tenantOf(ctx, t, c, volumeName)

	if _, err := ChownVolumePaths(ctx, c, tenant, []string{whereItsVolumeLies}, userGivenToThePart, groupGivenToThePart); err != nil {
		t.Fatal(err)
	}
	owners := map[string]string{
		inTheFirstPart(fileOfTheFirstPart): ownerGivenToThePart,
		firstPartOfTheVolume:               ownerGivenToThePart,
		fileOfTheSecondPart:                ownerOfWhatTheSeedMade,
		fileOfTheFirstPart:                 ownerOfWhatTheSeedMade,
	}
	for name, want := range owners {
		if got := statInTheVolume(ctx, t, c, whole, formatOfAnOwner, name); got != want {
			t.Errorf("%s belongs to %s, want %s", name, got, want)
		}
	}
}

// A database's folder is emptied before its dump is loaded. Where that folder
// is a part of a volume, the other parts are other containers' data.
func TestEmptyingADatabasesFolderEmptiesItsPartOfTheVolumeOnly(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), holderTestTimeout)
	defer cancel()
	volumeName, whole := volumeOfTwoTenants(ctx, t, c)
	tenant := tenantOf(ctx, t, c, volumeName)

	if err := WipeDir(ctx, c, tenant, whereItsVolumeLies); err != nil {
		t.Fatal(err)
	}
	theVolumeHolds(ctx, t, c, whole, fileOfTheFirstPart, fileOfTheSecondPart)
}

// The daemon fills an empty part of a volume with what a container's image has
// at that place, as it fills an empty volume. A helper that writes into a part
// brings nothing of its own image with it.
func TestAHelperThatWritesCopiesNothingIntoAnEmptyPart(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), holderTestTimeout)
	defer cancel()
	volumeName, whole := volumeSeenWhole(ctx, t, c)
	ofTheImage, err := ExecCapture(ctx, c, whole, []string{"ls", "-A", folderTheImageFills})
	if err != nil {
		t.Fatal(err)
	}
	if len(strings.Fields(string(ofTheImage))) == 0 {
		t.Skipf("the helper's image has nothing at %s to fill a part with", folderTheImageFills)
	}
	inTheVolume(ctx, t, c, whole, "mkdir", "-p", whereTheSeedLies+"/"+firstPartOfTheVolume)
	tenant, err := tenantAt(ctx, t, c, volumeName, folderTheImageFills)
	if err != nil {
		t.Fatal(err)
	}

	if err := WriteFileToVolume(ctx, c, tenant, folderTheImageFills+"/"+fileThatIsWritten, strings.NewReader(contentThatIsRestored)); err != nil {
		t.Fatal(err)
	}
	theVolumeHolds(ctx, t, c, whole, inTheFirstPart(fileThatIsWritten))
}

// The daemon starts nothing that mounts a part its volume does not hold, which
// is why a restore makes the part first.
func TestAPartAVolumeDoesNotHoldIsMadeOnce(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), holderTestTimeout)
	defer cancel()
	volumeName, whole := volumeSeenWhole(ctx, t, c)
	part := VolumePart{Volume: volumeName, Subpath: firstPartOfTheVolume, Destination: whereItsVolumeLies}

	if _, err := tenantAt(ctx, t, c, volumeName, whereItsVolumeLies); err == nil || !strings.Contains(err.Error(), saidOfAPartThatIsMissing) {
		t.Fatalf("the test is void: the daemon answered %v for a container that mounts a part its volume does not hold", err)
	}
	made, err := EnsureVolumeParts(ctx, c, []VolumePart{part})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(made, []VolumePart{part}) {
		t.Errorf("made %+v, want the one part that was not there", made)
	}
	if got := statInTheVolume(ctx, t, c, whole, formatOfAnOwner, firstPartOfTheVolume); got != ownerOfWhatTheSeedMade {
		t.Errorf("the part that was made belongs to %s", got)
	}
	for _, folder := range []string{path.Dir(firstPartOfTheVolume), firstPartOfTheVolume} {
		if got := statInTheVolume(ctx, t, c, whole, formatOfAMode, folder); got != modeOfWhatIsMade {
			t.Errorf("%s was made with the mode %s, want %s", folder, got, modeOfWhatIsMade)
		}
	}
	if _, err := tenantAt(ctx, t, c, volumeName, whereItsVolumeLies); err != nil {
		t.Errorf("a container that mounts the part still does not start: %v", err)
	}
	again, err := EnsureVolumeParts(ctx, c, []VolumePart{part})
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Errorf("a part that is there was made again: %+v", again)
	}
	theVolumeHolds(ctx, t, c, whole)
}

// A part a restore makes is root's. The data the restore lays into it gives it
// the owner and the mode the backup read, as it does to a part that was there.
func TestARestoreGivesAMadePartTheOwnerAndModeItWasBackedUpWith(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), holderTestTimeout)
	defer cancel()
	backedUpVolume, backedUpWhole := volumeOfTwoTenants(ctx, t, c)
	inTheVolume(ctx, t, c, backedUpWhole, "chown", ownerGivenToThePart, whereTheSeedLies+"/"+firstPartOfTheVolume)
	inTheVolume(ctx, t, c, backedUpWhole, "chmod", modeGivenToThePart, whereTheSeedLies+"/"+firstPartOfTheVolume)
	stream, err := TarVolumesFrom(ctx, c, tenantOf(ctx, t, c, backedUpVolume), []string{whereItsVolumeLies})
	if err != nil {
		t.Fatal(err)
	}
	archive, readErr := io.ReadAll(stream)
	if err := errors.Join(readErr, stream.Close()); err != nil {
		t.Fatal(err)
	}
	restoredVolume, restoredWhole := volumeSeenWhole(ctx, t, c)
	if _, err := EnsureVolumeParts(ctx, c, []VolumePart{{Volume: restoredVolume, Subpath: firstPartOfTheVolume, Destination: whereItsVolumeLies}}); err != nil {
		t.Fatal(err)
	}
	madeOwner := statInTheVolume(ctx, t, c, restoredWhole, formatOfAnOwner, firstPartOfTheVolume)
	madeMode := statInTheVolume(ctx, t, c, restoredWhole, formatOfAMode, firstPartOfTheVolume)
	if madeOwner == ownerGivenToThePart || madeMode == modeGivenToThePart {
		t.Fatalf("the test is void: the part was made with the owner %s and the mode %s already", madeOwner, madeMode)
	}
	t.Logf("the part was made with the owner %s and the mode %s", madeOwner, madeMode)

	if err := UntarToVolumes(ctx, c, tenantOf(ctx, t, c, restoredVolume), bytes.NewReader(archive)); err != nil {
		t.Fatal(err)
	}
	if got := statInTheVolume(ctx, t, c, restoredWhole, formatOfAnOwner, firstPartOfTheVolume); got != ownerGivenToThePart {
		t.Errorf("the part belongs to %s, want %s", got, ownerGivenToThePart)
	}
	if got := statInTheVolume(ctx, t, c, restoredWhole, formatOfAMode, firstPartOfTheVolume); got != modeGivenToThePart {
		t.Errorf("the part has the mode %s, want %s", got, modeGivenToThePart)
	}
	theVolumeHolds(ctx, t, c, restoredWhole, inTheFirstPart(fileOfTheFirstPart))
}

// A link in a volume leads wherever whoever wrote it chose. Nothing is made
// through one, and it is no refusal either: the daemon follows a link inside
// the volume, and says so itself where it leads to nothing.
func TestNothingIsMadeThroughALink(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), holderTestTimeout)
	defer cancel()
	volumeName, whole := volumeSeenWhole(ctx, t, c)
	inTheVolume(ctx, t, c, whole, "mkdir", whereTheSeedLies+"/"+folderBesideTheParts)
	inTheVolume(ctx, t, c, whole, "ln", "-s", folderBesideTheParts, whereTheSeedLies+"/"+folderTheLinkStandsFor)

	made, err := EnsureVolumeParts(ctx, c, []VolumePart{{Volume: volumeName, Subpath: firstPartOfTheVolume, Destination: whereItsVolumeLies}})
	if err != nil {
		t.Errorf("a link on the way to the part is refused: %v", err)
	}
	if len(made) != 0 {
		t.Errorf("made %+v through a link", made)
	}
	listed, err := ExecCapture(ctx, c, whole, []string{"ls", "-A", whereTheSeedLies + "/" + folderBesideTheParts})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(listed)); len(got) != 0 {
		t.Errorf("the folder the link leads to holds %v", got)
	}
}

// The daemon mounts a part that lies behind a link inside the volume. A
// restore into such a container is given the part by the daemon as well, and
// so writes where the container reads.
func TestARestoreIntoAPartBehindALinkWritesWhereTheContainerReads(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), holderTestTimeout)
	defer cancel()
	volumeName, whole := volumeSeenWhole(ctx, t, c)
	inTheVolume(ctx, t, c, whole, "mkdir", "-p", whereTheSeedLies+"/"+partBehindTheLink)
	inTheVolume(ctx, t, c, whole, "ln", "-s", folderBesideTheParts, whereTheSeedLies+"/"+folderTheLinkStandsFor)
	tenant := tenantOf(ctx, t, c, volumeName)

	made, err := EnsureVolumeParts(ctx, c, []VolumePart{{Volume: volumeName, Subpath: firstPartOfTheVolume, Destination: whereItsVolumeLies}})
	if err != nil || len(made) != 0 {
		t.Errorf("made %+v, with the error %v, where the part is there behind a link", made, err)
	}
	member := strings.TrimPrefix(asTheTenantHasIt(fileThatIsRestored), "/")
	if err := UntarToVolumes(ctx, c, tenant, tarOf(t, map[string]string{member: contentThatIsRestored})); err != nil {
		t.Fatal(err)
	}
	theVolumeHolds(ctx, t, c, whole, partBehindTheLink+"/"+fileThatIsRestored)
}

// A part may be one file, and the daemon mounts it. It is there, so nothing is
// made, and it stays the file it is.
func TestAPartThatIsOneFileIsLeftAsItIs(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), holderTestTimeout)
	defer cancel()
	volumeName, whole := volumeSeenWhole(ctx, t, c)
	inTheVolume(ctx, t, c, whole, "mkdir", whereTheSeedLies+"/"+folderTheLinkStandsFor)
	inTheVolume(ctx, t, c, whole, "touch", whereTheSeedLies+"/"+firstPartOfTheVolume)

	made, err := EnsureVolumeParts(ctx, c, []VolumePart{{Volume: volumeName, Subpath: firstPartOfTheVolume, Destination: whereItsVolumeLies}})
	if err != nil {
		t.Errorf("a part that is one file is refused: %v", err)
	}
	if len(made) != 0 {
		t.Errorf("made %+v where the part is a file", made)
	}
	theVolumeHolds(ctx, t, c, whole, firstPartOfTheVolume)
	if _, err := tenantAt(ctx, t, c, volumeName, whereItsVolumeLies); err != nil {
		t.Errorf("the test is void: the daemon does not start a container that mounts a part that is one file: %v", err)
	}
}

// A file on the way to a part is not replaced by a folder. The part cannot be
// made inside it, and the container that mounts the part would not start.
func TestAFileOnTheWayToAPartIsNotReplaced(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), holderTestTimeout)
	defer cancel()
	volumeName, whole := volumeSeenWhole(ctx, t, c)
	inTheVolume(ctx, t, c, whole, "touch", whereTheSeedLies+"/"+folderTheLinkStandsFor)

	made, err := EnsureVolumeParts(ctx, c, []VolumePart{{Volume: volumeName, Subpath: firstPartOfTheVolume, Destination: whereItsVolumeLies}})
	if err == nil || !strings.Contains(err.Error(), saidOfAFolderInsideAFile) {
		t.Errorf("the error is %v, want one that says a file is in the way", err)
	}
	if len(made) != 0 {
		t.Errorf("made %+v over a file", made)
	}
	theVolumeHolds(ctx, t, c, whole, folderTheLinkStandsFor)
}
