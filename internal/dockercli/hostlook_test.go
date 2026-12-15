package dockercli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
)

// SP-4: a helper that looks at a host path is given that path, not the host.

const (
	fakeHelperID = "helper-1"
	// daemonRefusalStart is how the daemon words its refusal of a bind whose
	// source is not there, up to the path (Docker Engine 29.10.1).
	daemonRefusalStart = `Error response from daemon: invalid mount config for type "bind": bind source path does not exist: `
)

// fakeHost stands for a daemon whose host holds only the paths in has. It
// refuses a bind of any other the way the daemon does, naming the first one,
// and keeps what every helper it did create was given.
type fakeHost struct {
	has     []string
	asked   int
	created [][]mount.Mount
}

func (host *fakeHost) create(_ context.Context, mounts []mount.Mount) (string, error) {
	host.asked++
	for _, given := range mounts {
		if !slices.Contains(host.has, given.Source) {
			return "", errors.New(daemonRefusalStart + given.Source)
		}
	}
	host.created = append(host.created, mounts)
	return fakeHelperID, nil
}

func sourcesOf(looks []hostLook) []string {
	sources := make([]string, 0, len(looks))
	for _, look := range looks {
		sources = append(sources, look.source)
	}
	return sources
}

func TestAHelperIsGivenOnlyThePathsTheHostHas(t *testing.T) {
	host := &fakeHost{has: []string{"/srv/app/data", "/srv/app/key"}}
	looks := hostLooksFor([]string{"/srv/gone", "/srv/app/data", "/srv/also gone", "/srv/app/key"})

	id, there, missing, err := createGivenOnly(context.Background(), host.create, looks)
	if err != nil || id != fakeHelperID {
		t.Fatalf("id %q, error %v", id, err)
	}
	if got := sourcesOf(there); !slices.Equal(got, []string{"/srv/app/data", "/srv/app/key"}) {
		t.Errorf("the helper was given %v", got)
	}
	if got := sourcesOf(missing); !slices.Equal(got, []string{"/srv/gone", "/srv/also gone"}) {
		t.Errorf("reported missing: %v", got)
	}
	if len(host.created) != 1 {
		t.Fatalf("%d helpers were created, and one was asked for", len(host.created))
	}
	for _, given := range host.created[0] {
		alone := given.BindOptions != nil && given.BindOptions.NonRecursive
		if given.Type != mount.TypeBind || !given.ReadOnly || !alone {
			t.Errorf("%s must be bound read-only and by itself, got %+v", given.Source, given)
		}
		if !strings.HasPrefix(given.Target, hostLookMountPrefix) {
			t.Errorf("%s is mounted at %s, outside %s", given.Source, given.Target, hostLookMountPrefix)
		}
	}
	// A path keeps its mount point through the refusals, so the answer read
	// back from a mount point is about the path that was asked.
	if there[0].target != hostLookMountPrefix+"1" || there[1].target != hostLookMountPrefix+"3" {
		t.Errorf("mount points moved: %+v", there)
	}
}

func TestNoHelperIsCreatedWhenTheHostHasNoneOfThePaths(t *testing.T) {
	host := &fakeHost{}
	id, there, missing, err := createGivenOnly(context.Background(), host.create, hostLooksFor([]string{"/srv/a", "/srv/b"}))
	if err != nil || id != "" || len(there) != 0 || len(missing) != 2 {
		t.Errorf("id %q, there %v, missing %v, error %v", id, there, missing, err)
	}
	if len(host.created) != 0 {
		t.Errorf("a helper was created with nothing to look at: %v", host.created)
	}
}

// "Missing" is grounds to create a path, or to stop a restore. Only the
// daemon's own word about one of the paths asked for may produce it.
func TestOnlyTheDaemonsOwnRefusalMakesAPathMissing(t *testing.T) {
	looks := hostLooksFor([]string{"/srv/app/data", "/srv/app/key"})
	refusals := map[string]string{
		"another failure":                  "Error response from daemon: No such image: sidecar",
		"a path that was not asked about":  daemonRefusalStart + "/srv/elsewhere",
		"a path that only starts the same": daemonRefusalStart + "/srv/app/data2",
		"text after the path":              daemonRefusalStart + "/srv/app/data (and more)",
	}
	for what, refusal := range refusals {
		if index, named := missingBindSource(errors.New(refusal), looks); named {
			t.Errorf("%s was read as naming path %d", what, index)
		}
		refusing := func(context.Context, []mount.Mount) (string, error) { return "", errors.New(refusal) }
		if _, _, missing, err := createGivenOnly(context.Background(), refusing, looks); err == nil || len(missing) != 0 {
			t.Errorf("%s: missing %v, error %v", what, missing, err)
		}
	}
	if index, named := missingBindSource(errors.New(daemonRefusalStart+"/srv/app/key"), looks); !named || index != 1 {
		t.Errorf("the daemon's refusal of the second path was read as (%d, %v)", index, named)
	}
}

func TestOnlyAbsolutePathsAreAskedAbout(t *testing.T) {
	looks := hostLooksFor([]string{"named-volume", "/srv/app/data/", "", "/srv/with\x00nul", "/srv/app//key"})
	if got := sourcesOf(looks); !slices.Equal(got, []string{"/srv/app/data", "/srv/app/key"}) {
		t.Errorf("asked the daemon about %v", got)
	}
	if looks[0].asked != "/srv/app/data/" || looks[1].asked != "/srv/app//key" {
		t.Errorf("the verdict must come back under the path as the caller named it: %+v", looks)
	}
}

// The room on a filesystem is asked of the folder itself, and of the nearest
// folder above a path the host does not have yet. Never of the host's root for
// a path that is there.
func TestFreeSpaceIsAskedOfTheNearestFolderTheHostHas(t *testing.T) {
	cases := []struct {
		has   []string
		given string
		asked int
	}{
		{[]string{"/", "/srv", "/srv/stacks", "/srv/stacks/app"}, "/srv/stacks/app", 1},
		{[]string{"/", "/srv", "/srv/stacks"}, "/srv/stacks", 2},
		{[]string{"/", "/srv"}, "/srv", 3},
		{[]string{"/"}, "/", 4},
	}
	for _, c := range cases {
		host := &fakeHost{has: c.has}
		id, given, err := createGivenNearest(context.Background(), host.create, "/srv/stacks/app")
		if err != nil || id != fakeHelperID || given != c.given {
			t.Errorf("host with %v: given %q (id %q, error %v), want %q", c.has, given, id, err, c.given)
			continue
		}
		if host.asked != c.asked || len(host.created) != 1 {
			t.Errorf("host with %v: the daemon was asked %d times and created %d helpers", c.has, host.asked, len(host.created))
			continue
		}
		if mounts := host.created[0]; len(mounts) != 1 || mounts[0].Source != c.given || mounts[0].Target != hostLookFirst {
			t.Errorf("host with %v: the helper was given %+v", c.has, mounts)
		}
	}

	nothing := &fakeHost{}
	if id, _, err := createGivenNearest(context.Background(), nothing.create, "/srv/stacks/app"); id != "" || err != nil {
		t.Errorf("a host that has not even a root gave helper %q, error %v", id, err)
	}
	failing := func(context.Context, []mount.Mount) (string, error) { return "", errors.New("no such image") }
	if _, _, err := createGivenNearest(context.Background(), failing, "/srv/stacks/app"); err == nil {
		t.Error("a create that failed for another reason was not reported")
	}
}

// No host path reaches the shell: the script names mount points only.
func TestHostLookScriptNamesMountPointsOnly(t *testing.T) {
	looks := hostLooksFor([]string{"/srv/my data", "/srv/it's; rm -rf /"})
	script := hostLookScript(looks)
	for _, look := range looks {
		if strings.Contains(script, look.source) {
			t.Errorf("the script holds the host path %q: %s", look.source, script)
		}
		if !strings.Contains(script, "'"+look.target+"'") {
			t.Errorf("the script does not ask about %s: %s", look.target, script)
		}
	}
}

// An unreadable line must produce NO verdict, not a wrong one: the caller treats
// "missing" as grounds to stop a restore, and "file" as grounds to write one.
func TestParseHostLook(t *testing.T) {
	looks := hostLooksFor([]string{"/volume1/docker/app/data", "/volume1/docker/app/secrets/key", "/srv/my data", "/srv/silent"})
	out := strings.Join([]string{
		hostLookMountPrefix + "0 directory",
		hostLookMountPrefix + "1 file\r",
		hostLookMountPrefix + "2 directory",
		hostLookMountPrefix + "3 garbage-kind",
		hostLookMountPrefix + "3 missing",
		hostLookMountPrefix + "9 directory",
		"nospace",
		"",
	}, "\n")
	kinds := parseHostLook(out, looks)

	want := map[string]HostPathKind{
		"/volume1/docker/app/data":        HostPathDir,
		"/volume1/docker/app/secrets/key": HostPathFile,
		"/srv/my data":                    HostPathDir,
	}
	if fmt.Sprint(kinds) != fmt.Sprint(want) {
		t.Errorf("verdicts %v, want %v", kinds, want)
	}
}

func TestALookingHelperIsNobodyAndHoldsNoCapability(t *testing.T) {
	confined := confineLooker(&container.HostConfig{Mounts: readOnlyBinds(hostLooksFor([]string{"/srv/app"}))})
	if len(confined.CapAdd) != 0 {
		t.Errorf("a helper that only looks was given back %v", confined.CapAdd)
	}
	if len(confined.CapDrop) != 1 || confined.CapDrop[0] != "ALL" {
		t.Errorf("every capability must be dropped, got %v", confined.CapDrop)
	}
	if confined.NetworkMode != helperNetwork || !slices.Contains(confined.SecurityOpt, helperNoNewPrivileges) {
		t.Errorf("network %q, security options %v", confined.NetworkMode, confined.SecurityOpt)
	}
	if len(confined.Mounts) != 1 {
		t.Error("the mounts a caller asked for must be left as given")
	}
	if uid, _, _ := strings.Cut(hostLookUser, ":"); uid == "" || uid == "0" {
		t.Errorf("a helper that only looks must not run as root, got %q", hostLookUser)
	}
}
