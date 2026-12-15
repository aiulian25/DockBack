package dockercli

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/errdefs"
)

// The daemon's socket, and a folder it lies in, are given to no helper: the
// daemon alone is asked whether its host has them.

// refusingDaemon stands for a daemon that is asked for a helper it cannot make.
// It names the first bind source its host has not, as the daemon does. When the
// host has them all its refusal is about the image, which the creator reads as
// no error. It keeps the sources of every request.
type refusingDaemon struct {
	has   []string
	asked [][]string
}

func (daemon *refusingDaemon) refuse(_ context.Context, mounts []mount.Mount) (string, error) {
	sources := make([]string, 0, len(mounts))
	for _, given := range mounts {
		sources = append(sources, given.Source)
	}
	daemon.asked = append(daemon.asked, sources)
	for _, source := range sources {
		if !slices.Contains(daemon.has, source) {
			return "", errors.New(daemonRefusalStart + source)
		}
	}
	return "", nil
}

func TestTheDaemonsSocketAndAFolderItLiesInAreWithheld(t *testing.T) {
	withheld := []string{
		"/var/run/docker.sock", "/run/docker.sock", "/", "/var", "/var/run", "/run",
		"/var/run/", "/var//run", "/var/lib/../run",
	}
	for _, hostPath := range withheld {
		if !ReachesDaemonSocket(hostPath) {
			t.Errorf("%s would be given to a helper", hostPath)
		}
	}
	given := []string{
		"/var/run/docker.sock.old", "/var/run/docker", "/run/docker", "/var/run/app", "/var/lib/docker",
		"/var/runtime", "/runner", "/srv/app", "/srv/docker.sock", "/run/user/1000/docker.sock",
	}
	for _, hostPath := range given {
		if ReachesDaemonSocket(hostPath) {
			t.Errorf("%s is neither the socket nor a folder it lies in, and was withheld", hostPath)
		}
	}
}

func TestWithheldPathsAreAskedOfTheDaemonAloneAndKeepTheirNames(t *testing.T) {
	given, withheld := splitWithheld(hostLooksFor([]string{"/srv/app", "/", "/run/docker.sock", "/srv/key", "/var/run/docker.sock/"}))
	if got := sourcesOf(given); !slices.Equal(got, []string{"/srv/app", "/srv/key"}) {
		t.Errorf("a helper would be given %v", got)
	}
	if got := sourcesOf(withheld); !slices.Equal(got, []string{"/", "/run/docker.sock", "/var/run/docker.sock"}) {
		t.Fatalf("the daemon alone would be asked about %v", got)
	}

	daemon := &refusingDaemon{has: []string{"/", "/var/run/docker.sock"}}
	kinds := map[string]HostPathKind{}
	if err := askDaemonAlone(context.Background(), daemon.refuse, withheld, kinds); err != nil {
		t.Fatal(err)
	}
	// The verdict comes back under the path as the caller named it.
	want := map[string]HostPathKind{"/": HostPathPresent, "/run/docker.sock": HostPathMissing, "/var/run/docker.sock/": HostPathPresent}
	if !maps.Equal(kinds, want) {
		t.Errorf("verdicts %v, want %v", kinds, want)
	}
	// The first thing asked is a path the host cannot have, by itself.
	if len(daemon.asked[0]) != 1 || !strings.HasPrefix(daemon.asked[0][0], absentPathPrefix) {
		t.Errorf("the daemon was first asked about %v", daemon.asked[0])
	}
}

func TestNothingIsAskedOfTheDaemonWhenNoPathIsWithheld(t *testing.T) {
	daemon := &refusingDaemon{}
	kinds := map[string]HostPathKind{}
	given, withheld := splitWithheld(hostLooksFor([]string{"/srv/app", "/srv/key"}))
	if err := askDaemonAlone(context.Background(), daemon.refuse, withheld, kinds); err != nil {
		t.Fatal(err)
	}
	if len(given) != 2 || len(daemon.asked) != 0 || len(kinds) != 0 {
		t.Errorf("given %v, asked %v, verdicts %v", sourcesOf(given), daemon.asked, kinds)
	}
}

// A daemon that looked for the image before it checked the bind sources would
// call every path present. It is found out by the path that cannot be there,
// and nothing it says is believed.
func TestADaemonThatLooksForTheImageFirstGivesNoVerdict(t *testing.T) {
	imageFirst := func(context.Context, []mount.Mount) (string, error) { return "", nil }
	kinds := map[string]HostPathKind{}
	_, withheld := splitWithheld(hostLooksFor([]string{"/", "/var/run/docker.sock"}))
	err := askDaemonAlone(context.Background(), imageFirst, withheld, kinds)
	if !errors.Is(err, errDaemonLooksForTheImageFirst) || len(kinds) != 0 {
		t.Errorf("verdicts %v, error %v", kinds, err)
	}
}

func TestAnyOtherRefusalGivesNoVerdict(t *testing.T) {
	failure := errors.New("Error response from daemon: something else went wrong")
	failsAfterTheFirst := func(_ context.Context, mounts []mount.Mount) (string, error) {
		if strings.HasPrefix(mounts[0].Source, absentPathPrefix) {
			return "", errors.New(daemonRefusalStart + mounts[0].Source)
		}
		return "", failure
	}
	kinds := map[string]HostPathKind{}
	_, withheld := splitWithheld(hostLooksFor([]string{"/", "/var/run/docker.sock"}))
	err := askDaemonAlone(context.Background(), failsAfterTheFirst, withheld, kinds)
	if !errors.Is(err, failure) || len(kinds) != 0 {
		t.Errorf("verdicts %v, error %v", kinds, err)
	}
}

// The container the daemon is asked for and cannot make is asked for as a
// looking helper is: as nobody, and marked as DockBack's own. A daemon that
// made it after all would have made one that holds as little.
func TestTheUnmakeableHelperIsAskedForAsALookingHelperIs(t *testing.T) {
	for _, image := range []string{"the-sidecar-image", imageNoDaemonHas} {
		config := lookerConfig(image)
		if config.Image != image || config.User != hostLookUser {
			t.Errorf("asked for from %q as %q", config.Image, config.User)
		}
		if _, marked := config.Labels[sidecarLabelKey]; !marked {
			t.Errorf("a helper from %s is not marked as DockBack's own: %v", image, config.Labels)
		}
	}
}

// "There" rests on one refusal only: the daemon's, for the image, with the
// status it gives a thing that is not found.
func TestOnlyARefusalForTheImageSaysThePathsAreThere(t *testing.T) {
	refusals := map[string]struct {
		refusal error
		want    bool
	}{
		"the image is not there":       {errdefs.NotFound(errors.New("No such image: " + imageNoDaemonHas)), true},
		"something else is not there":  {errdefs.NotFound(errors.New("network dockback-none not found")), false},
		"the words without the status": {errors.New("No such image: " + imageNoDaemonHas), false},
		"a bind source is not there":   {errdefs.InvalidParameter(errors.New(daemonRefusalStart + "/srv/gone")), false},
	}
	for what, refused := range refusals {
		if got := refusedForTheImage(refused.refusal); got != refused.want {
			t.Errorf("%s: read as a refusal for the image: %v", what, got)
		}
	}
}
