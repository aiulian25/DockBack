package dockercli

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/client"
)

// As the daemon has it: asked about its own socket and its host's root, it
// answers, and it makes no container to do so.

const (
	// createdSettle is how long the daemon is given to tell of a container it
	// made once the work has ended.
	createdSettle = 500 * time.Millisecond
	hostRoot      = "/"
)

// containersCreatedDuring runs work and returns how many containers of any
// kind the daemon says it created meanwhile.
func containersCreatedDuring(t *testing.T, c *client.Client, work func()) int {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	created, ended := c.Events(ctx, events.ListOptions{Filters: filters.NewArgs(
		filters.Arg("type", string(events.ContainerEventType)),
		filters.Arg("event", string(events.ActionCreate)),
	)})
	count := 0
	counted := make(chan struct{})
	go func() {
		defer close(counted)
		for {
			select {
			case <-created:
				count++
			case <-ended:
				return
			}
		}
	}()
	work()
	time.Sleep(createdSettle)
	stop()
	<-counted
	return count
}

func skipWithoutTheUsualSocket(t *testing.T) {
	t.Helper()
	if _, err := os.Lstat(DaemonSocketPath); err != nil {
		t.Skipf("this host has no %s: %v", DaemonSocketPath, err)
	}
}

func TestTheDaemonIsAskedAboutItsSocketAndItsHostsRootAndMakesNothing(t *testing.T) {
	c := dockerForTest(t)
	skipWithoutTheUsualSocket(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var kinds map[string]HostPathKind
	var err error
	created := containersCreatedDuring(t, c, func() {
		kinds, err = ProbeHostPaths(ctx, c, []string{DaemonSocketPath, hostRoot})
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]HostPathKind{DaemonSocketPath: HostPathPresent, hostRoot: HostPathPresent}; !maps.Equal(kinds, want) {
		t.Errorf("verdicts %v, want %v", kinds, want)
	}
	if created != 0 {
		t.Errorf("the daemon made %d container(s) to say whether its socket and its host's root are there", created)
	}

	// Asked beside a folder a helper may look at, the two are still given to
	// none: the one helper that is made holds the folder and nothing else.
	folder := t.TempDir()
	gone := filepath.Join(folder, "gone")
	var made [][]given
	created = containersCreatedDuring(t, c, func() {
		made = helpersMadeDuring(t, c, func() {
			kinds, err = ProbeHostPaths(ctx, c, []string{DaemonSocketPath, folder, hostRoot, gone})
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]HostPathKind{DaemonSocketPath: HostPathPresent, folder: HostPathDir, hostRoot: HostPathPresent, gone: HostPathMissing}
	if !maps.Equal(kinds, want) {
		t.Errorf("verdicts %v, want %v", kinds, want)
	}
	if created != 1 || len(made) != 1 || !slices.Equal(made[0], givenReadOnly(folder)) {
		t.Errorf("the daemon made %d container(s), and its helpers were given %v: one helper was to be made, and given %s alone", created, made, folder)
	}
	mustNotExist(t, gone)
}

// What the answers rest on: this daemon names a bind source its host has not
// before it looks for the image, and makes nothing while it is asked.
func TestTheDaemonNamesASourceItsHostHasNotBeforeItLooksForTheImage(t *testing.T) {
	c := dockerForTest(t)
	skipWithoutTheUsualSocket(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	gone := filepath.Join(t.TempDir(), "gone")

	kinds := map[string]HostPathKind{}
	var err error
	created := containersCreatedDuring(t, c, func() {
		err = askDaemonAlone(ctx, refusedCreator(c), hostLooksFor([]string{hostRoot, gone, DaemonSocketPath}), kinds)
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]HostPathKind{hostRoot: HostPathPresent, gone: HostPathMissing, DaemonSocketPath: HostPathPresent}; !maps.Equal(kinds, want) {
		t.Errorf("verdicts %v, want %v", kinds, want)
	}
	if created != 0 {
		t.Errorf("the daemon made %d container(s) while it was asked", created)
	}
	mustNotExist(t, gone)
}
