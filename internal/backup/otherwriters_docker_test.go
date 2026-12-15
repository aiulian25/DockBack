package backup

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/volume"
)

const (
	seededModificationTime = int64(1_000_000_000)
	busyFile               = "data/busy"
	steadyFile             = "data/steady"
	appendFiveTimesASecond = `while true; do echo line >> /shared/busy; sleep 0.2; done`
	timeForSeveralAppends  = 2 * time.Second
)

// The other-writer rule against a real daemon and a named volume. A container
// that is never started stands for the stopped target; a second one has the
// same volume mounted elsewhere and appends to one of its two files. The node
// is asked about both, and only the appended one is another writer's change.
func TestTheNodeSaysWhichFileAnotherRunningContainerChanged(t *testing.T) {
	cli := redactionClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	name := fmt.Sprintf("dback-otherwriter-%d", time.Now().UnixNano())
	if _, err := cli.VolumeCreate(ctx, volume.CreateOptions{Name: name}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.VolumeRemove(context.Background(), name, true) })
	inVolume(t, cli, name, fmt.Sprintf(`printf old > /config/busy && printf old > /config/steady && touch -d @%d /config/busy /config/steady`, seededModificationTime))

	target, err := cli.ContainerCreate(ctx,
		&container.Config{Image: redactionTestImage, Cmd: []string{"sleep", "300"}},
		&container.HostConfig{Binds: []string{name + ":/data"}}, nil, nil, name)
	if err != nil {
		t.Fatal(err)
	}
	writerName := name + "-writer"
	writer, err := cli.ContainerCreate(ctx,
		&container.Config{Image: redactionTestImage, Cmd: []string{"sh", "-c", appendFiveTimesASecond}},
		&container.HostConfig{Binds: []string{name + ":/shared"}}, nil, nil, writerName)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{target.ID, writer.ID} {
		t.Cleanup(func() {
			_ = cli.ContainerRemove(context.Background(), id, container.RemoveOptions{Force: true})
		})
	}

	writeBegan := time.Now()
	if err := cli.ContainerStart(ctx, writer.ID, container.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(timeForSeveralAppends)

	different := []string{busyFile, steadyFile}
	evidence, err := gatherOtherWriterEvidence(ctx, cli, target.ID, different, writeBegan)
	if err != nil {
		t.Fatalf("asking the node: %v", err)
	}
	for _, indexPath := range different {
		if !slices.Equal(evidence.Writers[indexPath], []string{writerName}) {
			t.Errorf("%s: the container with the same volume mounted is its other writer, got %v", indexPath, evidence.Writers[indexPath])
		}
	}
	if got := evidence.ModifiedAt[steadyFile]; got != seededModificationTime {
		t.Errorf("the file nobody touched was last modified at %d, the node said %d", seededModificationTime, got)
	}
	if got := evidence.ModifiedAt[busyFile]; got < evidence.RestoreBegan {
		t.Errorf("the appended file was modified at %d, before the restore began at %d on the node's clock", got, evidence.RestoreBegan)
	}

	idx := VolIndex{Entries: []FileEntry{
		{Path: busyFile, MtimeUnix: seededModificationTime},
		{Path: steadyFile, MtimeUnix: seededModificationTime},
	}}
	if changed := changedByOtherWriters(idx, different, evidence); !slices.Equal(changed, []string{busyFile}) {
		t.Fatalf("only the appended file is the other container's change, got %v", changed)
	}
	neverStarted(t, cli, target.ID)
}
