package backup

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"

	"dockback/internal/store"
)

// FIX-093. An application image that bundles its own database keeps the data in
// a folder of the application's volume: Guacamole's /config holds postgres/ and
// the application's own settings beside it. The dump stands for the postgres
// folder only. The whole /config mount used to be dropped, and with it the
// settings no dump contains.

const (
	guacamoleImage   = "jwetzell/guacamole:latest"
	applicationMount = "/config"
	embeddedDataDir  = "/config/postgres"
	otherMount       = "/recordings"
	selectionNode    = "node1"
	guacamoleName    = "guacamole"
)

func guacamoleWith(mounts ...string) types.ContainerJSON {
	points := make([]types.MountPoint, 0, len(mounts))
	for _, destination := range mounts {
		points = append(points, types.MountPoint{Type: "volume", Name: "vol" + strings.ReplaceAll(destination, "/", "_"), Destination: destination})
	}
	return types.ContainerJSON{
		ContainerJSONBase: &types.ContainerJSONBase{Name: "/" + guacamoleName},
		Config:            &container.Config{Image: guacamoleImage},
		Mounts:            points,
	}
}

func selectionEngine(t *testing.T) *Engine {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return &Engine{Store: st, Log: func(string, string, string) {}}
}

func TestTheApplicationsMountIsKeptBesideAnEmbeddedDump(t *testing.T) {
	choices := map[string]struct {
		saved    []string
		explicit []string
	}{
		"the default selection":    {},
		"a saved selection":        {saved: []string{applicationMount, otherMount}},
		"an explicit selection":    {explicit: []string{applicationMount, otherMount}},
		"a saved selection of one": {saved: []string{applicationMount}},
	}
	for name, choice := range choices {
		e := selectionEngine(t)
		if choice.saved != nil {
			e.saveMountSelection(selectionNode, guacamoleName, choice.saved, []string{applicationMount, otherMount})
		}
		opts := Options{NodeID: selectionNode, IncludeMounts: choice.explicit}

		captured, _, skipped := e.selectMounts(context.Background(), nil, guacamoleWith(applicationMount, otherMount), opts, "id", dumpInsideApplication(embeddedDataDir))

		if !slices.Contains(captured, applicationMount) {
			t.Errorf("%s: %s holds the application's settings and must be captured, got %v (skipped %+v)", name, applicationMount, captured, skipped)
		}
	}
}

func TestAMountThatIsOnlyTheEmbeddedDataIsLeftToTheDump(t *testing.T) {
	e := selectionEngine(t)

	captured, _, skipped := e.selectMounts(context.Background(), nil, guacamoleWith(applicationMount, embeddedDataDir), Options{NodeID: selectionNode}, "id", dumpInsideApplication(embeddedDataDir))

	if slices.Contains(captured, embeddedDataDir) {
		t.Errorf("a mount at the data directory holds only what the dump replaces: %v", captured)
	}
	if !slices.Contains(captured, applicationMount) {
		t.Errorf("the application's own mount above it stays: %v", captured)
	}
	for _, skip := range skipped {
		if skip.Destination == embeddedDataDir {
			t.Errorf("the dumped mount is not a gap to report: %+v", skip)
		}
	}
}

// With no dump (no server found, or the dump failed) nothing is left out.
func TestWithoutADumpTheApplicationsMountIsCapturedWhole(t *testing.T) {
	e := selectionEngine(t)

	captured, _, _ := e.selectMounts(context.Background(), nil, guacamoleWith(applicationMount), Options{NodeID: selectionNode}, "id", dumpedData{})

	if !slices.Contains(captured, applicationMount) {
		t.Fatalf("no dump was taken, so the mount is the only copy: %v", captured)
	}
	if excluded := (Options{}).excludeSubPaths(); len(excluded) != 0 {
		t.Errorf("and nothing inside it may be left out: %v", excluded)
	}
}

func TestWhatADumpReplacesDependsOnWhoseMountItIs(t *testing.T) {
	mounts := []string{"/var/lib/postgresql", "/config", "/config/postgres", "/data"}
	cases := map[string]struct {
		dumped dumpedData
		want   []string
	}{
		"an engine's own image: every mount the data lies in":       {dumpOfEngine("/var/lib/postgresql/18/docker"), []string{"/var/lib/postgresql"}},
		"inside an application: only a mount at the data directory": {dumpInsideApplication("/config/postgres"), []string{"/config/postgres"}},
		"inside an application with no such mount: nothing":         {dumpInsideApplication("/config/db"), nil},
		"no dump: nothing": {dumpedData{}, nil},
	}
	for name, tc := range cases {
		if got := tc.dumped.mountsReplaced(mounts); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}

// Both capture paths leave the embedded data directory itself out of the file
// copy once the parent is kept, and the picker asks the same question.
func TestEveryPathUsesTheSharedRuleForAnEmbeddedDump(t *testing.T) {
	read := func(file string) string {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return string(src)
	}
	group := functionBody(t, read("consistent.go"), "func (e *Engine) prepareServiceCapture(")
	for _, want := range []string{"dumpInsideApplication(embedded.DataDir)", "sopts.embeddedDataDir = embedded.DataDir"} {
		if !strings.Contains(group, want) {
			t.Errorf("the group path must hold %q", want)
		}
	}
	single := functionBody(t, read("engine.go"), "func (e *Engine) Run(")
	for _, want := range []string{"dumpInsideApplication(embedded.DataDir)", "opts.embeddedDataDir = embedded.DataDir"} {
		if !strings.Contains(single, want) {
			t.Errorf("the single path must hold %q", want)
		}
	}
	if picker := read("mounts.go"); !strings.Contains(picker, "dumpInsideApplication(p.EmbeddedDump.DataDir)") {
		t.Error("the picker must use the shared rule")
	}
}
