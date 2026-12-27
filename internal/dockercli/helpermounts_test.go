package dockercli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
)

// SP-6: a helper is given the mounts of the container it works for, and never
// the Docker socket or a folder the socket lies in.

const (
	nameOfTheTarget        = "app"
	idOfTheTarget          = "4f0c2d9a71be5e3a"
	volumeOfTheTarget      = "app_data"
	storeOfItsVolume       = "/var/lib/docker/volumes/app_data/_data"
	whereItsVolumeLies     = "/data"
	folderOfTheTarget      = "/srv/app/config"
	whereItsFolderLies     = "/config"
	partOfTheVolume        = "tenants/one"
	fileInItsVolume        = "/data/app.db"
	entryInItsVolume       = "data/app.db"
	userOfTheApplication   = "1000:1000"
	pathOfEveryImage       = "/images/"
	pathThatDescribesOne   = "/json"
	imageTheDaemonHas      = `{"Id":"sha256:image-of-the-helper"}`
	refusalOfTheCreate     = `{"message":"the helper is refused here"}`
	sourceThatWritesMounts = "helpermounts.go"
	wholeAttachmentLiteral = "VolumesFrom:"
	commentOpening         = "//"

	pathOfItsArchive          = "/archive"
	headerOfThePathStat       = "X-Docker-Container-Path-Stat"
	statOfAnyPath             = "{}"
	typeOfAnArchive           = "application/x-tar"
	folderTheSocketLiesIn     = "/var/run"
	whereTheFolderInsideLies  = "/data/run"
	entryInTheFolderInside    = "data/run/docker.pid"
	entryBesideTheFolder      = "data/runner/state"
	contentOfAnyEntry         = "kept\n"
	theDaemonsArchiveOfAMount = "the daemon's own archive"
	aHelpersArchiveOfAMount   = "a helper's archive"
)

// mountsOfItsOwn are a volume the container writes and a folder it only reads.
func mountsOfItsOwn() []types.MountPoint {
	return []types.MountPoint{
		{Type: mount.TypeVolume, Name: volumeOfTheTarget, Source: storeOfItsVolume, Destination: whereItsVolumeLies, RW: true},
		{Type: mount.TypeBind, Source: folderOfTheTarget, Destination: whereItsFolderLies, RW: false},
	}
}

// mountsThatReachTheDaemon are the daemon's socket under both its names, and
// each folder one of them lies in, writable and read-only.
func mountsThatReachTheDaemon() []types.MountPoint {
	return []types.MountPoint{
		{Type: mount.TypeBind, Source: "/var/run/docker.sock", Destination: "/var/run/docker.sock", RW: true},
		{Type: mount.TypeBind, Source: "/run/docker.sock", Destination: "/run/docker.sock", RW: false},
		{Type: mount.TypeBind, Source: "/", Destination: "/host", RW: false},
		{Type: mount.TypeBind, Source: "/var/run", Destination: "/host/var/run", RW: true},
		{Type: mount.TypeBind, Source: "/run/", Destination: "/hostrun", RW: false},
		{Type: mount.TypeBind, Source: "/var", Destination: "/hostvar", RW: false},
	}
}

// aTargetThatMounts describes a container the way the daemon does.
func aTargetThatMounts(points ...[]types.MountPoint) types.ContainerJSON {
	return types.ContainerJSON{
		ContainerJSONBase: &types.ContainerJSONBase{ID: idOfTheTarget, HostConfig: &container.HostConfig{}},
		Mounts:            slices.Concat(points...),
	}
}

// givenByHold is what a helper is given of mountsOfItsOwn, in the classic -v
// form, for each way of holding them.
var givenByHold = map[mountsHeld][]string{
	heldWritable:                {"app_data:/data:rw", "/srv/app/config:/config:rw"},
	heldReadOnly:                {"app_data:/data:ro,nocopy", "/srv/app/config:/config:ro"},
	heldAsTheContainerHoldsThem: {"app_data:/data:rw,nocopy", "/srv/app/config:/config:ro"},
}

func TestNoHelperIsGivenTheSocketOrAFolderItLiesIn(t *testing.T) {
	points := slices.Concat(mountsThatReachTheDaemon(), mountsOfItsOwn())
	for held, want := range givenByHold {
		binds, mounts := held.mountsGiven(points, nil)
		if !slices.Equal(binds, want) {
			t.Errorf("hold %d: the helper is given %v, want %v", held, binds, want)
		}
		if len(mounts) != 0 {
			t.Errorf("hold %d: the helper is given %+v as well", held, mounts)
		}
	}
}

// The helper that unpacks a restore is told where its mounts lie, so that a
// link under one of them cannot decide where a file lands. What it is not
// given is not among them.
func TestTheRootsARestoreWritesUnderAreTheMountsItsHelperIsGiven(t *testing.T) {
	roots := restoreMountRoots(slices.Concat(mountsThatReachTheDaemon(), mountsOfItsOwn()))
	if want := []string{whereItsVolumeLies, whereItsFolderLies}; !slices.Equal(roots, want) {
		t.Errorf("a restore writes under %v, want %v", roots, want)
	}
}

func TestTheWithheldMountsAreTheOnesThatReachTheDaemon(t *testing.T) {
	reaching := mountsThatReachTheDaemon()
	withheld := WithheldMounts(slices.Concat(mountsOfItsOwn(), reaching))
	if len(withheld) != len(reaching) {
		t.Fatalf("withheld %+v, want the %d that reach the daemon", withheld, len(reaching))
	}
	for i, point := range withheld {
		if point.Source != reaching[i].Source || point.Destination != reaching[i].Destination {
			t.Errorf("withheld mount %d is %s at %s, want %s at %s", i, point.Source, point.Destination, reaching[i].Source, reaching[i].Destination)
		}
	}
	// A volume is the daemon's to store, wherever that is: only a bind can hand
	// a helper a path of the host.
	volumeStoredUnderVar := types.MountPoint{Type: mount.TypeVolume, Name: volumeOfTheTarget, Source: "/var", Destination: whereItsVolumeLies}
	if got := WithheldMounts([]types.MountPoint{volumeStoredUnderVar}); len(got) != 0 {
		t.Errorf("a volume was withheld: %+v", got)
	}
}

func TestAContainerThatHoldsNeitherIsAttachedWhole(t *testing.T) {
	target := aTargetThatMounts(mountsOfItsOwn())
	references := map[mountsHeld]string{
		heldReadOnly:                idOfTheTarget + ":ro",
		heldAsTheContainerHoldsThem: idOfTheTarget,
	}
	for held, reference := range references {
		hostConfig := held.attached(target)
		if !slices.Equal(hostConfig.VolumesFrom, []string{reference}) {
			t.Errorf("hold %d: attached with %v, want %s", held, hostConfig.VolumesFrom, reference)
		}
		if len(hostConfig.Binds) != 0 || len(hostConfig.Mounts) != 0 {
			t.Errorf("hold %d: mounts are named as well: %v %+v", held, hostConfig.Binds, hostConfig.Mounts)
		}
		if hostConfig.NetworkMode != helperNetwork {
			t.Errorf("hold %d: the helper has the network %q", held, hostConfig.NetworkMode)
		}
	}
}

func TestAContainerThatHoldsTheDaemonIsAttachedMountByMount(t *testing.T) {
	target := aTargetThatMounts(mountsOfItsOwn(), mountsThatReachTheDaemon())
	for _, held := range []mountsHeld{heldReadOnly, heldAsTheContainerHoldsThem} {
		hostConfig := held.attached(target)
		if len(hostConfig.VolumesFrom) != 0 {
			t.Errorf("hold %d: every mount of the container is attached: %v", held, hostConfig.VolumesFrom)
		}
		if !slices.Equal(hostConfig.Binds, givenByHold[held]) {
			t.Errorf("hold %d: the helper is given %v, want %v", held, hostConfig.Binds, givenByHold[held])
		}
		if len(hostConfig.Mounts) != 0 {
			t.Errorf("hold %d: the helper is given %+v as well", held, hostConfig.Mounts)
		}
		if hostConfig.NetworkMode != helperNetwork {
			t.Errorf("hold %d: the helper has the network %q", held, hostConfig.NetworkMode)
		}
	}
}

// A container may mount a part of a volume. --volumes-from gives a helper that
// part, and so does a helper that is given the mounts one by one: the whole
// volume would put files at paths the container does not have them at.
func TestAPartOfAVolumeIsGivenAsThatPart(t *testing.T) {
	target := aTargetThatMounts(mountsOfItsOwn(), mountsThatReachTheDaemon())
	target.HostConfig.Mounts = []mount.Mount{
		{Type: mount.TypeVolume, Source: volumeOfTheTarget, Target: whereItsVolumeLies + "/", VolumeOptions: &mount.VolumeOptions{Subpath: partOfTheVolume}},
		{Type: mount.TypeVolume, Source: "whole_volume", Target: "/whole", VolumeOptions: &mount.VolumeOptions{}},
		{Type: mount.TypeBind, Source: folderOfTheTarget, Target: whereItsFolderLies},
	}
	writes := map[mountsHeld]bool{heldReadOnly: false, heldAsTheContainerHoldsThem: true}
	for held, writesTheVolume := range writes {
		hostConfig := held.attached(target)
		if !slices.Equal(hostConfig.Binds, givenByHold[held][1:]) {
			t.Errorf("hold %d: the helper is given %v in the -v form, want only the folder", held, hostConfig.Binds)
		}
		if len(hostConfig.Mounts) != 1 {
			t.Fatalf("hold %d: the helper is given %+v, want the part of the volume alone", held, hostConfig.Mounts)
		}
		part := hostConfig.Mounts[0]
		if part.Type != mount.TypeVolume || part.Source != volumeOfTheTarget || part.Target != whereItsVolumeLies || part.ReadOnly == writesTheVolume {
			t.Errorf("hold %d: the part of the volume is given as %+v", held, part)
		}
		if part.VolumeOptions == nil || part.VolumeOptions.Subpath != partOfTheVolume || !part.VolumeOptions.NoCopy {
			t.Errorf("hold %d: the volume is given with %+v, want its part and nothing copied into it", held, part.VolumeOptions)
		}
	}
}

// A helper that writes is given the part too. The archive of a restore, and
// every path such a helper is asked about, are named as the container has them:
// with the whole volume at that place they would be at its root, and a helper
// that removes or changes an owner would reach what else the volume holds.
func TestEveryHelperThatWritesIsGivenAPartOfAVolumeAsThatPart(t *testing.T) {
	target := aTargetThatMounts(mountsOfItsOwn())
	target.HostConfig.Mounts = []mount.Mount{
		{Type: mount.TypeVolume, Source: volumeOfTheTarget, Target: whereItsVolumeLies, VolumeOptions: &mount.VolumeOptions{Subpath: partOfTheVolume}},
	}
	daemon := aDaemonThatHolds(t, target)
	for _, each := range workOnATarget {
		if each.held != heldWritable {
			continue
		}
		helper, asked := theOneHelperAsked(t, daemon, each.what, each.run)
		if !asked {
			continue
		}
		hostConfig := helper.HostConfig
		if !slices.Equal(hostConfig.Binds, givenByHold[heldWritable][1:]) {
			t.Errorf("%s: the helper is given %v in the -v form, want only the folder", each.what, hostConfig.Binds)
		}
		if len(hostConfig.Mounts) != 1 {
			t.Errorf("%s: the helper is given %+v, want the part of the volume alone", each.what, hostConfig.Mounts)
			continue
		}
		part := hostConfig.Mounts[0]
		if part.Type != mount.TypeVolume || part.Source != volumeOfTheTarget || part.Target != whereItsVolumeLies || part.ReadOnly {
			t.Errorf("%s: the part of the volume is given as %+v", each.what, part)
		}
		if part.VolumeOptions == nil || part.VolumeOptions.Subpath != partOfTheVolume || !part.VolumeOptions.NoCopy {
			t.Errorf("%s: the volume is given with %+v, want its part and nothing copied into it", each.what, part.VolumeOptions)
		}
	}
}

func TestAPathWithAColonIsGivenThroughTheMountAPI(t *testing.T) {
	points := []types.MountPoint{
		{Type: mount.TypeBind, Source: "/srv/odd:name", Destination: "/odd", RW: true},
		{Type: mount.TypeVolume, Name: volumeOfTheTarget, Destination: "/odd:destination", RW: true},
	}
	binds, mounts := heldReadOnly.mountsGiven(points, nil)
	if len(binds) != 0 || len(mounts) != len(points) {
		t.Fatalf("given %v and %+v, want both through the mount API", binds, mounts)
	}
	folder, volume := mounts[0], mounts[1]
	if folder.Type != mount.TypeBind || folder.Source != "/srv/odd:name" || !folder.ReadOnly || folder.VolumeOptions != nil {
		t.Errorf("the folder is given as %+v", folder)
	}
	if volume.Type != mount.TypeVolume || volume.Source != volumeOfTheTarget || !volume.ReadOnly || volume.VolumeOptions == nil || !volume.VolumeOptions.NoCopy {
		t.Errorf("the volume is given as %+v", volume)
	}
}

// targetDaemon stands in for a daemon that has the helper's image and one
// container. It describes that container, keeps what each helper was to be
// created with, and refuses the create, which ends the helper's work there.
type targetDaemon struct {
	client  *client.Client
	target  types.ContainerJSON
	mutex   sync.Mutex
	askedOf []helperAsked
	// archive is what the daemon's own archive of the container holds, and
	// archivesAsked how often it was asked for.
	archive       []byte
	archivesAsked int
}

// helperAsked is what one helper was to be created with.
type helperAsked struct {
	HostConfig container.HostConfig
	Labels     map[string]string
	User       string
}

func aDaemonThatHolds(t *testing.T, target types.ContainerJSON) *targetDaemon {
	t.Helper()
	daemon := &targetDaemon{target: target}
	server := httptest.NewServer(http.HandlerFunc(daemon.answer))
	t.Cleanup(server.Close)
	daemonClient, err := client.NewClientWithOpts(client.WithHost("tcp://"+server.Listener.Addr().String()), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { daemonClient.Close() })
	daemon.client = daemonClient
	return daemon
}

func (daemon *targetDaemon) answer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("API-Version", apiVersionOfTheDaemon)
	w.Header().Set("Content-Type", "application/json")
	asked := r.URL.Path
	isAnImage := strings.Contains(asked, pathOfEveryImage) && strings.HasSuffix(asked, pathThatDescribesOne)
	switch {
	case strings.HasSuffix(asked, pingOfTheDaemon):
	case isAnImage:
		_, _ = w.Write([]byte(imageTheDaemonHas))
	case strings.HasSuffix(asked, pathOfEveryContainer+nameOfTheTarget+pathThatDescribesOne):
		_ = json.NewEncoder(w).Encode(daemon.target)
	case strings.HasSuffix(asked, pathThatCreatesOne):
		daemon.keepWhatWasAsked(r)
		refuseTheHelper(w)
	case strings.HasSuffix(asked, pathOfEveryContainer+nameOfTheTarget+pathOfItsArchive):
		daemon.answerWithItsArchive(w)
	default:
		refuseTheHelper(w)
	}
}

func (daemon *targetDaemon) answerWithItsArchive(w http.ResponseWriter) {
	daemon.mutex.Lock()
	daemon.archivesAsked++
	daemon.mutex.Unlock()
	w.Header().Set(headerOfThePathStat, base64.StdEncoding.EncodeToString([]byte(statOfAnyPath)))
	w.Header().Set("Content-Type", typeOfAnArchive)
	_, _ = w.Write(daemon.archive)
}

func (daemon *targetDaemon) archivesAskedFor() int {
	daemon.mutex.Lock()
	defer daemon.mutex.Unlock()
	return daemon.archivesAsked
}

func refuseTheHelper(w http.ResponseWriter) {
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = w.Write([]byte(refusalOfTheCreate))
}

func (daemon *targetDaemon) keepWhatWasAsked(r *http.Request) {
	var asked helperAsked
	_ = json.NewDecoder(r.Body).Decode(&asked)
	daemon.mutex.Lock()
	defer daemon.mutex.Unlock()
	daemon.askedOf = append(daemon.askedOf, asked)
}

// askedDuring runs work and returns what each helper it asked for was to be
// created with.
func (daemon *targetDaemon) askedDuring(work func()) []helperAsked {
	daemon.mutex.Lock()
	daemon.askedOf = nil
	daemon.mutex.Unlock()
	work()
	daemon.mutex.Lock()
	defer daemon.mutex.Unlock()
	return slices.Clone(daemon.askedOf)
}

// workOnATarget is every piece of work that makes a helper and gives it a
// container's mounts, with how that helper holds them. Each ends at the create
// the stand-in daemon refuses.
var workOnATarget = []struct {
	what string
	held mountsHeld
	run  func(ctx context.Context, c *client.Client)
}{
	{"finding stale folders", heldReadOnly, func(ctx context.Context, c *client.Client) {
		_, _ = FindStaleDirs(ctx, c, nameOfTheTarget, []string{whereItsVolumeLies}, []string{"*.tmp"}, time.Hour)
	}},
	{"reading certificates", heldReadOnly, func(ctx context.Context, c *client.Client) {
		_, _ = ReadCertificates(ctx, c, nameOfTheTarget, []string{whereItsVolumeLies})
	}},
	{"reading file modes", heldReadOnly, func(ctx context.Context, c *client.Client) {
		_, _ = FileModes(ctx, c, nameOfTheTarget, []string{fileInItsVolume})
	}},
	{"measuring the mounts", heldReadOnly, func(ctx context.Context, c *client.Client) {
		_, _, _, _ = MountSizesFrom(ctx, c, nameOfTheTarget, []string{whereItsVolumeLies})
	}},
	{"looking for SQLite databases", heldReadOnly, func(ctx context.Context, c *client.Client) {
		_, _ = DetectSQLiteFiles(ctx, c, nameOfTheTarget, []string{whereItsVolumeLies})
	}},
	{"snapshotting SQLite databases", heldReadOnly, func(ctx context.Context, c *client.Client) {
		_, _ = SnapshotSQLite(ctx, c, nameOfTheTarget, []string{fileInItsVolume})
	}},
	{"archiving the mounts", heldReadOnly, func(ctx context.Context, c *client.Client) {
		_, _ = TarVolumesFrom(ctx, c, nameOfTheTarget, []string{whereItsVolumeLies})
	}},
	{"running a command that reads", heldReadOnly, func(ctx context.Context, c *client.Client) {
		_, _ = CaptureSidecarRO(ctx, c, nameOfTheTarget, []string{"true"})
	}},
	{"archiving listed entries", heldReadOnly, func(ctx context.Context, c *client.Client) {
		_, _ = TarVolumeEntries(ctx, c, nameOfTheTarget, []string{entryInItsVolume})
	}},
	{"testing what the application can write", heldAsTheContainerHoldsThem, func(ctx context.Context, c *client.Client) {
		_, _ = CaptureSidecarAs(ctx, c, nameOfTheTarget, userOfTheApplication, []string{"true"})
	}},
	{"setting a file aside", heldWritable, func(ctx context.Context, c *client.Client) {
		_ = CopyFileAsideInContainer(ctx, c, nameOfTheTarget, fileInItsVolume, fileInItsVolume+".aside")
	}},
	{"deleting what a later backup no longer has", heldWritable, func(ctx context.Context, c *client.Client) {
		_ = DeleteVolumePaths(ctx, c, nameOfTheTarget, []string{entryInItsVolume})
	}},
	{"writing one file", heldWritable, func(ctx context.Context, c *client.Client) {
		_ = WriteFileToVolume(ctx, c, nameOfTheTarget, fileInItsVolume, strings.NewReader(""))
	}},
	{"laying SQLite snapshots back", heldWritable, func(ctx context.Context, c *client.Client) {
		_, _ = OverlaySQLiteRestore(ctx, c, nameOfTheTarget, strings.NewReader(""), []string{fileInItsVolume})
	}},
	{"unpacking a restore", heldWritable, func(ctx context.Context, c *client.Client) {
		_ = UntarToVolumes(ctx, c, nameOfTheTarget, strings.NewReader(""))
	}},
	{"giving the files their owner", heldWritable, func(ctx context.Context, c *client.Client) {
		_, _ = ChownVolumePaths(ctx, c, nameOfTheTarget, []string{whereItsVolumeLies}, 1000, 1000)
	}},
	{"emptying a database's folder", heldWritable, func(ctx context.Context, c *client.Client) {
		_ = WipeDir(ctx, c, nameOfTheTarget, whereItsVolumeLies+"/pg")
	}},
}

// theOneHelperAsked returns what the one helper a piece of work asked for was
// to be created with.
func theOneHelperAsked(t *testing.T, daemon *targetDaemon, what string, run func(ctx context.Context, c *client.Client)) (helperAsked, bool) {
	t.Helper()
	asked := daemon.askedDuring(func() { run(context.Background(), daemon.client) })
	if len(asked) != 1 {
		t.Errorf("%s: %d helpers were asked for, and one does this work", what, len(asked))
		return helperAsked{}, false
	}
	return asked[0], true
}

// DockBack finds its helpers by their mark: to remove one it left behind, to
// keep one out of the list of containers, and to leave one out when it asks
// who else mounts a folder. A helper without the mark is one nothing looks at,
// and so one nobody could say what it was given.
func TestEveryHelperOfAContainerCarriesTheMarkOfAHelper(t *testing.T) {
	daemon := aDaemonThatHolds(t, aTargetThatMounts(mountsOfItsOwn()))
	for _, each := range workOnATarget {
		helper, asked := theOneHelperAsked(t, daemon, each.what, each.run)
		if !asked {
			continue
		}
		if !carriesSidecarLabel(helper.Labels) {
			t.Errorf("%s: the helper carries the labels %v, and not the mark of a helper", each.what, helper.Labels)
		}
	}
}

func TestEveryHelperOfAContainerThatHoldsTheDaemonIsCreatedWithoutIt(t *testing.T) {
	daemon := aDaemonThatHolds(t, aTargetThatMounts(mountsThatReachTheDaemon(), mountsOfItsOwn()))
	for _, each := range workOnATarget {
		helper, asked := theOneHelperAsked(t, daemon, each.what, each.run)
		if !asked {
			continue
		}
		hostConfig := helper.HostConfig
		if len(hostConfig.VolumesFrom) != 0 {
			t.Errorf("%s: every mount of the container is attached: %v", each.what, hostConfig.VolumesFrom)
		}
		if !slices.Equal(hostConfig.Binds, givenByHold[each.held]) {
			t.Errorf("%s: the helper is given %v, want %v", each.what, hostConfig.Binds, givenByHold[each.held])
		}
		if len(hostConfig.Mounts) != 0 {
			t.Errorf("%s: the helper is given %+v as well", each.what, hostConfig.Mounts)
		}
		if hostConfig.NetworkMode != helperNetwork {
			t.Errorf("%s: the helper has the network %q", each.what, hostConfig.NetworkMode)
		}
	}
}

// A container that mounts neither the socket nor a folder it lies in gets the
// helpers it always did: one that reads attached with --volumes-from, by the
// id the daemon answered with, and one that writes given each mount writable.
func TestTheHelpersOfAnyOtherContainerAreCreatedAsBefore(t *testing.T) {
	daemon := aDaemonThatHolds(t, aTargetThatMounts(mountsOfItsOwn()))
	attachedWhole := map[mountsHeld][]string{
		heldReadOnly:                {idOfTheTarget + ":ro"},
		heldAsTheContainerHoldsThem: {idOfTheTarget},
	}
	namedOneByOne := map[mountsHeld][]string{heldWritable: givenByHold[heldWritable]}
	for _, each := range workOnATarget {
		helper, asked := theOneHelperAsked(t, daemon, each.what, each.run)
		if !asked {
			continue
		}
		hostConfig := helper.HostConfig
		if !slices.Equal(hostConfig.VolumesFrom, attachedWhole[each.held]) {
			t.Errorf("%s: attached with %v, want %v", each.what, hostConfig.VolumesFrom, attachedWhole[each.held])
		}
		if !slices.Equal(hostConfig.Binds, namedOneByOne[each.held]) {
			t.Errorf("%s: the helper is given %v, want %v", each.what, hostConfig.Binds, namedOneByOne[each.held])
		}
		if len(hostConfig.Mounts) != 0 {
			t.Errorf("%s: the helper is given %+v as well", each.what, hostConfig.Mounts)
		}
	}
}

// A daemon that answers for a container without its identity has not said what
// that container mounts. A helper that reads is then not made at all.
func TestAHelperIsNotMadeForATargetTheDaemonDoesNotDescribe(t *testing.T) {
	daemon := aDaemonThatHolds(t, types.ContainerJSON{})
	var err error
	asked := daemon.askedDuring(func() {
		_, err = CaptureSidecarRO(context.Background(), daemon.client, nameOfTheTarget, []string{"true"})
	})
	if !errors.Is(err, errTargetNotDescribed) {
		t.Errorf("the error is %v", err)
	}
	if len(asked) != 0 {
		t.Errorf("a helper was asked for all the same: %+v", asked)
	}
}

// A helper that writes is not made for such a container either. It would be
// given nothing, and what it wrote would be gone with it.
func TestAHelperThatWritesIsNotMadeForATargetTheDaemonDoesNotDescribe(t *testing.T) {
	daemon := aDaemonThatHolds(t, types.ContainerJSON{})
	var err error
	asked := daemon.askedDuring(func() {
		err = UntarToVolumes(context.Background(), daemon.client, nameOfTheTarget, strings.NewReader(""))
	})
	if !errors.Is(err, errTargetNotDescribed) {
		t.Errorf("the error is %v", err)
	}
	if len(asked) != 0 {
		t.Errorf("a helper was asked for all the same: %+v", asked)
	}
}

// Where no helper can start, a backup reads a mount through the daemon's own
// archive of the container. That archive walks into every mount that lies
// inside the one it was asked for. What it holds of a mount no helper is given
// is left out, and what lies beside that mount is kept.
func TestTheDaemonsOwnArchiveLeavesOutWhatNoHelperIsGiven(t *testing.T) {
	folderInside := types.MountPoint{Type: mount.TypeBind, Source: folderTheSocketLiesIn, Destination: whereTheFolderInsideLies, RW: false}
	daemon := aDaemonThatHolds(t, aTargetThatMounts(mountsOfItsOwn(), []types.MountPoint{folderInside}))
	daemon.archive = tarOf(t, map[string]string{
		entryInItsVolume:       contentOfAnyEntry,
		entryInTheFolderInside: contentOfAnyEntry,
		entryBesideTheFolder:   contentOfAnyEntry,
	}).Bytes()

	archive, err := TarViaArchiveAPI(context.Background(), daemon.client, nameOfTheTarget, []string{whereItsVolumeLies}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	if got, want := memberNames(t, archive), []string{entryInItsVolume, entryBesideTheFolder}; !slices.Equal(got, want) {
		t.Errorf("%s holds %v, want %v", theDaemonsArchiveOfAMount, got, want)
	}
}

// A daemon that does not say what the container mounts is not asked for an
// archive of it: what to leave out of that archive is then not known.
func TestTheDaemonsOwnArchiveIsNotReadOfATargetTheDaemonDoesNotDescribe(t *testing.T) {
	daemon := aDaemonThatHolds(t, types.ContainerJSON{})
	_, err := TarViaArchiveAPI(context.Background(), daemon.client, nameOfTheTarget, []string{whereItsVolumeLies}, nil)
	if !errors.Is(err, errTargetNotDescribed) {
		t.Errorf("the error is %v", err)
	}
	if asked := daemon.archivesAskedFor(); asked != 0 {
		t.Errorf("%s was asked for %d times all the same", theDaemonsArchiveOfAMount, asked)
	}
}

// --volumes-from gives a helper every mount a container has, the Docker socket
// among them. One place decides whether a container may be attached that way,
// so a new helper cannot quietly be given a container's mounts whole.
func TestOnlyOnePlaceAttachesAContainersMountsWhole(t *testing.T) {
	sources, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range sources {
		if strings.HasSuffix(source, "_test.go") || source == sourceThatWritesMounts {
			continue
		}
		content, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		for number, line := range strings.Split(string(content), "\n") {
			written := strings.TrimSpace(line)
			if strings.HasPrefix(written, commentOpening) || !strings.Contains(written, wholeAttachmentLiteral) {
				continue
			}
			t.Errorf("%s:%d attaches a container's mounts whole, past the rule in %s: %s", source, number+1, sourceThatWritesMounts, written)
		}
	}
}
