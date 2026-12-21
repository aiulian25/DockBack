package dockercli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/client"
)

// SP-4, as the daemon has it: each helper that works on a folder or a file of
// the host is created with that folder or file, and with nothing wider. A
// helper lives for one question, so the daemon is asked what its helpers hold
// over and over while the work runs.

// helperLookPause is the time between two looks at the daemon's helpers. A
// helper lives through a start and at least one command, which is many times
// longer.
const helperLookPause = 10 * time.Millisecond

// projectArchiveCap is more than the one small file these tests capture.
const projectArchiveCap = 1 << 20

// given is one thing the daemon says a helper was given.
type given struct {
	source   string
	writable bool
}

func (g given) String() string {
	if g.writable {
		return g.source + " (writable)"
	}
	return g.source + " (read-only)"
}

func givenReadOnly(sources ...string) []given {
	held := make([]given, 0, len(sources))
	for _, source := range sources {
		held = append(held, given{source: source})
	}
	return held
}

func givenWritable(sources ...string) []given {
	held := make([]given, 0, len(sources))
	for _, source := range sources {
		held = append(held, given{source: source, writable: true})
	}
	return held
}

// helpersNow returns what each of DockBack's helpers the daemon has is given,
// by the helper's id.
func helpersNow(ctx context.Context, c *client.Client) (map[string][]given, error) {
	helpers, err := c.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(filters.Arg("label", sidecarLabelKey))})
	if err != nil {
		return nil, err
	}
	held := make(map[string][]given, len(helpers))
	for _, helper := range helpers {
		mounts := make([]given, 0, len(helper.Mounts))
		for _, mounted := range helper.Mounts {
			mounts = append(mounts, given{source: mounted.Source, writable: mounted.RW})
		}
		slices.SortFunc(mounts, func(a, b given) int { return strings.Compare(a.source, b.source) })
		held[helper.ID] = mounts
	}
	return held, nil
}

// helpersMadeDuring runs work and returns what each helper the daemon had
// meanwhile, and had not before, was given.
func helpersMadeDuring(t *testing.T, c *client.Client, work func()) [][]given {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	before, err := helpersNow(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	var made [][]given
	known := map[string]bool{}
	for id := range before {
		known[id] = true
	}
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		for ctx.Err() == nil {
			held, _ := helpersNow(ctx, c)
			for id, mounts := range held {
				if known[id] {
					continue
				}
				known[id] = true
				made = append(made, mounts)
			}
			time.Sleep(helperLookPause)
		}
	}()
	work()
	stop()
	<-watched
	return made
}

func TestEachHostHelperIsGivenOnlyWhatItWorksOn(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	host := t.TempDir()
	const neighboursFile = "stacks/neighbour/docker-compose.yml"
	writeFiles(t, host, map[string]string{
		"stacks/app/docker-compose.yml": "services: {app: {image: alpine}}\n",
		"stacks/app/.env":               "TOKEN=abc\n",
		"stacks/app/data/file.txt":      "data\n",
		neighboursFile:                  "services: {}\n",
	})
	app := filepath.Join(host, "stacks/app")
	data, envFile := filepath.Join(app, "data"), filepath.Join(app, ".env")
	gone, notYet := filepath.Join(app, "gone"), filepath.Join(app, "not/there/yet")
	newFolder, newFile := filepath.Join(app, "cache"), filepath.Join(app, "secrets/key")
	var archive bytes.Buffer

	work := []struct {
		what  string
		run   func() error
		given []given
	}{
		{"asking which bind sources the host has", func() error {
			_, err := ProbeHostPaths(ctx, c, []string{data, envFile, gone})
			return err
		}, givenReadOnly(envFile, data)},
		{"measuring the room a folder has", func() error {
			_, err := FSFreeBytes(ctx, c, data)
			return err
		}, givenReadOnly(data)},
		{"measuring the room a folder that is not there yet would have", func() error {
			_, err := FSFreeBytes(ctx, c, notYet)
			return err
		}, givenReadOnly(app)},
		{"measuring the daemon's own store", func() error {
			_, err := DaemonStoreFreeBytes(ctx, c)
			return err
		}, givenReadOnly()},
		{"reading the stack's .env", func() error {
			_, err := ReadHostFile(ctx, c, envFile, MaxComposeFetchBytes)
			return err
		}, givenReadOnly(envFile)},
		{"capturing the project's folder", func() error {
			folder, err := OpenProjectFolder(ctx, c, app)
			if err != nil {
				return err
			}
			defer folder.Close()
			_, err = folder.Tar(ctx, []string{"docker-compose.yml"}, &archive, projectArchiveCap)
			return err
		}, givenReadOnly(app)},
		{"creating a bind source that is a folder and one that is a file", func() error {
			return EnsureHostPaths(ctx, c, []HostPathSpec{{Path: newFolder, Kind: MountKindDir}, {Path: newFile, Kind: MountKindFile}})
		}, givenWritable(newFolder, filepath.Dir(newFile))},
		{"writing one file back", func() error {
			return WriteHostFile(ctx, c, newFile, []byte("key\n"), "", "")
		}, givenWritable(filepath.Dir(newFile))},
		{"rebuilding the stack's folder", func() error {
			_, err := ReconstructStackDirWithEnv(ctx, c, app, "docker-compose.yml", []byte("services: {rebuilt: {image: alpine}}\n"), nil, "", ReplaceExisting)
			return err
		}, givenWritable(app)},
		{"restoring the project's folder", func() error {
			_, err := RestoreProjectFolder(ctx, c, app, "", &archive)
			return err
		}, givenWritable(app)},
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
	mustNotExist(t, gone)
	mustNotExist(t, filepath.Join(app, "not"))
	if got, _ := os.ReadFile(filepath.Join(host, neighboursFile)); string(got) != "services: {}\n" {
		t.Errorf("the stack beside it was changed: %q", got)
	}
	if beside := entryNames(t, filepath.Join(host, "stacks")); !slices.Equal(beside, []string{"app", "neighbour"}) {
		t.Errorf("the folder that holds the stacks now holds %v", beside)
	}
}
