package dockercli

import (
	"bytes"
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
)

// On a daemon, with the engine's own image: the dump a restore writes back is
// left as the engine leaves its own, and the engine loads it, both where the
// image's start-up script gives it the data folder as root and where the
// engine runs as its own user from the start.

const (
	// imageOfTheEngine is the engine a dump is restored into. The tests that
	// need it are skipped on a daemon that does not hold it: pull it there
	// first.
	imageOfTheEngine               = "redis:7.4-alpine@sha256:7f7d30b7fdd09467bac58198a1f166dd69789d348d4fe859cccb20e0cf287fbe"
	userOfTheEngine                = "redis"
	clientOfTheEngine              = "redis-cli"
	whereTheEngineKeepsData        = "/data"
	engineTestTimeout              = 5 * time.Minute
	engineAnswersWithin            = time.Minute
	engineIsAskedEvery             = time.Second
	engineIsPinged                 = "ping"
	engineAnswersAPing             = "PONG"
	engineIsToldToSet              = "set"
	engineIsToldToSave             = "save"
	engineSaidOK                   = "OK"
	engineIsAskedHowManyKeys       = "dbsize"
	engineIsAskedForAKey           = "get"
	keysOfTheEngine                = 3
	keyOfTheEngine                 = "key-%d"
	valueOfTheEngine               = "value-%d"
	firstKeyOfTheEngine            = 1
	formatOfAModeAndOwner          = "%a %u:%g"
	modeOfADumpOnTheDaemon         = "600"
	modeOfAFolderOnTheDaemon       = "700"
	contentOfALinksFileOnTheDaemon = "not the dump"
	plantALinkScript               = `printf '%s' "$1" > "$2" && ln -s "$2" "$3"`
	nameOfThePlantingScript        = "plant"
	theFolderAVolumeIsSeenAt       = ""
	separatorOfAModeAndAnOwner     = " "
	readTheFile                    = "cat"
	// aboveTheTopFolder is what path.Dir says of a folder at the top of a path
	// inside the volume.
	aboveTheTopFolder = "."
)

// engineOver starts the engine over the volume, as user when one is given, and
// waits until it answers.
func engineOver(ctx context.Context, t *testing.T, c *client.Client, volumeName, user string) string {
	t.Helper()
	if _, _, err := c.ImageInspectWithRaw(ctx, imageOfTheEngine); err != nil {
		t.Skipf("the daemon does not hold %s: pull it first (%v)", imageOfTheEngine, err)
	}
	made, err := c.ContainerCreate(ctx, &container.Config{Image: imageOfTheEngine, User: user},
		&container.HostConfig{Binds: []string{volumeName + pathSeparatorOfBinds + whereTheEngineKeepsData}}, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeContainer(c, made.ID) })
	startTheEngine(ctx, t, c, made.ID)
	return made.ID
}

func startTheEngine(ctx context.Context, t *testing.T, c *client.Client, engine string) {
	t.Helper()
	if err := c.ContainerStart(ctx, engine, container.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(engineAnswersWithin)
	for askTheEngine(ctx, c, engine, engineIsPinged) != engineAnswersAPing {
		if time.Now().After(deadline) {
			t.Fatalf("the engine did not answer within %s", engineAnswersWithin)
		}
		time.Sleep(engineIsAskedEvery)
	}
}

// askTheEngine is what the engine's client says to those words, or nothing.
func askTheEngine(ctx context.Context, c *client.Client, engine string, words ...string) string {
	said, err := ExecCapture(ctx, c, engine, append([]string{clientOfTheEngine}, words...))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(said))
}

// filledAndSaved gives the engine its keys, has it save them, and returns the
// dump it wrote.
func filledAndSaved(ctx context.Context, t *testing.T, c *client.Client, engine string) []byte {
	t.Helper()
	for key := firstKeyOfTheEngine; key <= keysOfTheEngine; key++ {
		if said := askTheEngine(ctx, c, engine, engineIsToldToSet, fmt.Sprintf(keyOfTheEngine, key), fmt.Sprintf(valueOfTheEngine, key)); said != engineSaidOK {
			t.Fatalf("the engine did not take a key: %q", said)
		}
	}
	if said := askTheEngine(ctx, c, engine, engineIsToldToSave); said != engineSaidOK {
		t.Fatalf("the engine did not save: %q", said)
	}
	dump, err := ExecCapture(ctx, c, engine, []string{readTheFile, path.Join(whereTheEngineKeepsData, nameOfADump)})
	if err != nil {
		t.Fatal(err)
	}
	return dump
}

// restoredAsARestoreDoes stops the engine, empties its data folder and writes
// the dump back, as a restore of the engine does.
func restoredAsARestoreDoes(ctx context.Context, t *testing.T, c *client.Client, engine string, dump []byte) {
	t.Helper()
	if err := c.ContainerStop(ctx, engine, container.StopOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := WipeDir(ctx, c, engine, whereTheEngineKeepsData); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileToVolume(ctx, c, engine, path.Join(whereTheEngineKeepsData, nameOfADump), bytes.NewReader(dump)); err != nil {
		t.Fatal(err)
	}
}

func TestValkeyRestoresItsSnapshotWithoutAMount(t *testing.T) {
	const image = "valkey/valkey:9@sha256:546304417feac0874c3dd576e0952c6bb8f06bb4093ea0c9ca303c73cf458f63"
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), engineTestTimeout)
	defer cancel()
	if _, _, err := c.ImageInspectWithRaw(ctx, image); err != nil {
		t.Skipf("pull %s on the test daemon: %v", image, err)
	}
	engine, err := c.ContainerCreate(ctx, &container.Config{Image: image}, nil, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeContainer(c, engine.ID) })
	startTheEngine(ctx, t, c, engine.ID)
	dump := filledAndSaved(ctx, t, c, engine.ID)
	if got := askTheEngine(ctx, c, engine.ID, "flushall"); got != engineSaidOK {
		t.Fatalf("creating a different destination state: %q", got)
	}
	if err := c.ContainerStop(ctx, engine.ID, container.StopOptions{}); err != nil {
		t.Fatal(err)
	}
	meta, err := RedisSnapshotInContainerLayer(ctx, c, engine.ID, whereTheEngineKeepsData)
	if err != nil || meta == nil {
		t.Fatalf("expected a snapshot in the stopped container's layer: %v, %v", meta, err)
	}
	meta.Size = int64(len(dump))
	if err := WriteRedisSnapshotToContainer(ctx, c, engine.ID, whereTheEngineKeepsData, *meta, bytes.NewReader(dump)); err != nil {
		t.Fatal(err)
	}
	startTheEngine(ctx, t, c, engine.ID)
	theEngineHoldsItsKeys(ctx, t, c, engine.ID)
	got, err := ExecCapture(ctx, c, engine.ID, []string{"stat", "-c", formatOfAModeAndOwner, "/data/dump.rdb"})
	want := fmt.Sprintf("600 %d:%d", meta.UID, meta.GID)
	if err != nil || strings.TrimSpace(string(got)) != want {
		t.Fatalf("snapshot mode and owner: got %q, want %q, err %v", got, want, err)
	}
}

func theEngineHoldsItsKeys(ctx context.Context, t *testing.T, c *client.Client, engine string) {
	t.Helper()
	if got := askTheEngine(ctx, c, engine, engineIsAskedHowManyKeys); got != strconv.Itoa(keysOfTheEngine) {
		t.Errorf("the engine holds %q keys, want %d", got, keysOfTheEngine)
	}
	key, value := fmt.Sprintf(keyOfTheEngine, firstKeyOfTheEngine), fmt.Sprintf(valueOfTheEngine, firstKeyOfTheEngine)
	if got := askTheEngine(ctx, c, engine, engineIsAskedForAKey, key); got != value {
		t.Errorf("the engine's %s holds %q, want %q", key, got, value)
	}
}

// viewerOf starts a container of the helper's image that mounts the volume
// whole, to look at it with.
func viewerOf(ctx context.Context, t *testing.T, c *client.Client, volumeName string) string {
	t.Helper()
	viewer, err := startedContainer(ctx, t, c, &container.HostConfig{Binds: []string{volumeName + pathSeparatorOfBinds + whereTheSeedLies}})
	if err != nil {
		t.Fatal(err)
	}
	return viewer
}

func modeAndOwner(mode, owner string) string { return mode + separatorOfAModeAndAnOwner + owner }

func TestARestoredDumpIsLeftAsTheEngineLeavesItsOwnAndTheEngineLoadsIt(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), engineTestTimeout)
	defer cancel()
	volumeName, _ := testVolume(ctx, t, c)
	engine := engineOver(ctx, t, c, volumeName, "")
	dump := filledAndSaved(ctx, t, c, engine)
	viewer := viewerOf(ctx, t, c, volumeName)
	asTheEngineLeftIt := statInTheVolume(ctx, t, c, viewer, formatOfAModeAndOwner, nameOfADump)
	ownerOfTheFolder := statInTheVolume(ctx, t, c, viewer, formatOfAnOwner, theFolderAVolumeIsSeenAt)

	restoredAsARestoreDoes(ctx, t, c, engine, dump)
	got := statInTheVolume(ctx, t, c, viewer, formatOfAModeAndOwner, nameOfADump)
	if got != asTheEngineLeftIt {
		t.Errorf("the restored dump is %q, and the engine left its own %q", got, asTheEngineLeftIt)
	}
	if want := modeAndOwner(modeOfADumpOnTheDaemon, ownerOfTheFolder); got != want {
		t.Errorf("the restored dump is %q, want %q: the mode %s, and the owner of the folder it lies in", got, want, modeOfADumpOnTheDaemon)
	}
	startTheEngine(ctx, t, c, engine)
	theEngineHoldsItsKeys(ctx, t, c, engine)
}

// Run as its own user, the engine is not given the data folder by its image's
// start-up script, which does that only when it starts as root.
func TestAnEngineThatRunsAsItsOwnUserLoadsARestoredDump(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), engineTestTimeout)
	defer cancel()
	volumeName, _ := testVolume(ctx, t, c)
	engine := engineOver(ctx, t, c, volumeName, userOfTheEngine)
	dump := filledAndSaved(ctx, t, c, engine)
	restoredAsARestoreDoes(ctx, t, c, engine, dump)
	startTheEngine(ctx, t, c, engine)
	theEngineHoldsItsKeys(ctx, t, c, engine)
}

func TestTheHelperWritesARestoredDumpThroughNoLink(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), engineTestTimeout)
	defer cancel()
	volumeName, _ := testVolume(ctx, t, c)
	viewer := viewerOf(ctx, t, c, volumeName)
	elsewhere := path.Join(whereTheSeedLies, fileALinkPointsAt)
	dump := path.Join(whereTheSeedLies, nameOfADump)
	inTheVolume(ctx, t, c, viewer, "sh", "-c", plantALinkScript, nameOfThePlantingScript, contentOfALinksFileOnTheDaemon, elsewhere, dump)
	if err := WriteFileToVolume(ctx, c, viewer, dump, strings.NewReader(contentOfARestoredDump)); err == nil {
		t.Error("the dump was written through a link")
	}
	held, err := ExecCapture(ctx, c, viewer, []string{readTheFile, elsewhere})
	if err != nil || string(held) != contentOfALinksFileOnTheDaemon {
		t.Errorf("the file the link points at holds %q (%v)", held, err)
	}
}

func TestAFolderMadeForARestoredDumpIsOpenToRootAlone(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), engineTestTimeout)
	defer cancel()
	volumeName, _ := testVolume(ctx, t, c)
	viewer := viewerOf(ctx, t, c, volumeName)
	dump := path.Join(folderMadeForTheDump, nameOfADump)
	if err := WriteFileToVolume(ctx, c, viewer, path.Join(whereTheSeedLies, dump), strings.NewReader(contentOfARestoredDump)); err != nil {
		t.Fatal(err)
	}
	for folder := folderMadeForTheDump; folder != aboveTheTopFolder; folder = path.Dir(folder) {
		if got := statInTheVolume(ctx, t, c, viewer, formatOfAModeAndOwner, folder); got != modeAndOwner(modeOfAFolderOnTheDaemon, rootOfTheHelper) {
			t.Errorf("%s was made as %q", folder, got)
		}
	}
	if got := statInTheVolume(ctx, t, c, viewer, formatOfAModeAndOwner, dump); got != modeAndOwner(modeOfADumpOnTheDaemon, rootOfTheHelper) {
		t.Errorf("the dump was written as %q", got)
	}
}
