package api

import (
	"strings"
	"testing"
	"time"

	"dockback/internal/backup"
	"dockback/internal/dockercli"
)

// An event-triggered snapshot is queued after Docker has already acted. These
// follow one event through to the queued job and check that the job captures the
// container the event was about, or says plainly that it captures something else.

const (
	autosnapNode   = "n1"
	autosnapName   = "immich-server"
	oldContainerID = "cid-old"
	newContainerID = "cid-new"
	autosnapImage  = "ghcr.io/immich-app/immich-server:v1"
)

type autosnapFixture struct {
	server *Server
}

func autosnapServer(t *testing.T, listed ...*dockercli.Container) autosnapFixture {
	t.Helper()
	s := nodeBackupServer(t)
	s.bcast = newBroadcaster(64)
	s.autosnapLast = map[string]time.Time{}
	s.stats[autosnapNode] = &nodeStat{Containers: listed}
	if err := s.saveAutosnap(map[string]bool{autosnapKey(autosnapNode, autosnapName): true}); err != nil {
		t.Fatal(err)
	}
	return autosnapFixture{server: s}
}

func (f autosnapFixture) queued(t *testing.T) []backup.Options {
	t.Helper()
	f.server.queueMu.Lock()
	defer f.server.queueMu.Unlock()
	var queued []backup.Options
	for _, job := range f.server.queue {
		queued = append(queued, job.opts)
	}
	return queued
}

func protectedContainerWithID(id string) *dockercli.Container {
	return &dockercli.Container{ID: id, Name: autosnapName, Image: autosnapImage}
}

func theOneQueued(t *testing.T, fixture autosnapFixture) backup.Options {
	t.Helper()
	queued := fixture.queued(t)
	if len(queued) != 1 {
		t.Fatalf("want exactly one queued snapshot, got %d: %+v", len(queued), queued)
	}
	return queued[0]
}

func TestAStopEventSnapshotsTheContainerItWasAbout(t *testing.T) {
	fixture := autosnapServer(t, protectedContainerWithID(oldContainerID))

	fixture.server.maybeAutosnap(autosnapNode, dockercli.ChangeEvent{Type: "container", Action: "die", ID: oldContainerID, Name: autosnapName})

	job := theOneQueued(t, fixture)
	if job.ContainerID != oldContainerID || job.Label != autosnapLabelPreChange {
		t.Fatalf("want %s labeled %q, got %s labeled %q", oldContainerID, autosnapLabelPreChange, job.ContainerID, job.Label)
	}
}

// The replacement finished before the event was handled: the name now belongs to
// a new container. A snapshot of it is filed as what it is.
func TestASnapshotOfAReplacementIsNotFiledAsThePreviousVersion(t *testing.T) {
	fixture := autosnapServer(t, protectedContainerWithID(newContainerID))

	fixture.server.maybeAutosnap(autosnapNode, dockercli.ChangeEvent{Type: "container", Action: "destroy", ID: oldContainerID, Name: autosnapName})

	job := theOneQueued(t, fixture)
	if job.ContainerID != newContainerID {
		t.Fatalf("the replacement is what can still be captured, got %s", job.ContainerID)
	}
	if job.Label == autosnapLabelPreChange || job.Label != autosnapLabelAfterChange {
		t.Fatalf("a replacement filed as %q", job.Label)
	}
	if !strings.HasPrefix(job.Label, "auto:") {
		t.Fatalf("retention counts automatic snapshots by the auto: prefix, got %q", job.Label)
	}
}

// Nothing is listed under the name any more. The snapshot goes after the event's
// own container, so it captures that one or fails; it cannot pick up another.
func TestAnEventForAnUnlistedContainerTargetsThatContainerOnly(t *testing.T) {
	fixture := autosnapServer(t)

	fixture.server.maybeAutosnap(autosnapNode, dockercli.ChangeEvent{Type: "container", Action: "destroy", ID: oldContainerID, Name: autosnapName})

	job := theOneQueued(t, fixture)
	if job.ContainerID != oldContainerID || job.Label != autosnapLabelPreChange {
		t.Fatalf("want %s labeled %q, got %s labeled %q", oldContainerID, autosnapLabelPreChange, job.ContainerID, job.Label)
	}
}

// The inventory can be older than the event: it still lists the container that
// stopped while its replacement is on the way. The queued job is tied to the old
// container's id, so a replacement that arrives before the job runs is not what
// gets captured under the pre-change label.
func TestAQueuedSnapshotStaysWithTheContainerTheEventNamed(t *testing.T) {
	fixture := autosnapServer(t, protectedContainerWithID(oldContainerID))
	fixture.server.maybeAutosnap(autosnapNode, dockercli.ChangeEvent{Type: "container", Action: "stop", ID: oldContainerID, Name: autosnapName})

	fixture.server.stats[autosnapNode] = &nodeStat{Containers: []*dockercli.Container{protectedContainerWithID(newContainerID)}}

	job := theOneQueued(t, fixture)
	if job.ContainerID != oldContainerID {
		t.Fatalf("the queued job moved to %s", job.ContainerID)
	}
}

func TestAnImagePullSnapshotsTheRunningContainerBeforeItIsReplaced(t *testing.T) {
	fixture := autosnapServer(t, protectedContainerWithID(oldContainerID))

	fixture.server.maybeAutosnap(autosnapNode, dockercli.ChangeEvent{Type: "image", Action: "pull", Image: "ghcr.io/immich-app/immich-server:v2"})

	job := theOneQueued(t, fixture)
	if job.ContainerID != oldContainerID || job.Label != autosnapLabelPreChange {
		t.Fatalf("want %s labeled %q, got %s labeled %q", oldContainerID, autosnapLabelPreChange, job.ContainerID, job.Label)
	}
}

func TestTheQueuedNoticeSaysWhichContainerIsCaptured(t *testing.T) {
	event := dockercli.ChangeEvent{Type: "container", Action: "destroy", ID: oldContainerID, Name: autosnapName}
	cases := []struct {
		source    autosnapSource
		wantLevel string
		wantText  string
	}{
		{autosnapSourceObserved, "INFO", "Pre-change snapshot queued"},
		{autosnapSourceUnlisted, "WARN", "will fail if Docker has already removed it"},
		{autosnapSourceReplaced, "WARN", "not a rollback point for the previous version"},
	}
	for _, c := range cases {
		level, text := autosnapQueuedNotice(autosnapTarget{Name: autosnapName, Source: c.source}, "node-one", event)
		if level != c.wantLevel || !strings.Contains(text, c.wantText) {
			t.Errorf("source %d: %s %q", c.source, level, text)
		}
	}
}
