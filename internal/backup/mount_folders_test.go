package backup

import (
	"context"
	"slices"
	"testing"

	"dockback/internal/dockercli"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
)

func TestMountFolderBoundaries(t *testing.T) {
	for _, raw := range []string{"null", "{}", `["/"]`, `["relative"]`, `["/srv/../other"]`, `["/srv/"]`, `["/proc"]`, `["/var/run"]`, `["/var/run/docker.sock"]`, `["/srv","/srv"]`} {
		if _, err := ParseMountFolders(raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	folders, err := ParseMountFolders(`["/storage/Team Files","/srv/data"]`)
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{"/srv/data", "/srv/data-old/config", "/srv/Data/other", "/srv/data/../other", "/srv/data//double", "/srv/data/./sub", "/var/run/docker.sock"} {
		if inheritedFolder(src, folders) != "" {
			t.Errorf("unexpected match %s", src)
		}
	}
	if got := inheritedFolder("/storage/Team Files/app/config", folders); got != "/storage/Team Files" {
		t.Fatal(got)
	}
}

func TestMountFolderOverridesOnlyDefaultsAndIsReversible(t *testing.T) {
	ms := []MountInfo{
		{Type: "bind", Source: "/srv/data/old", Destination: "/old", RW: true},
		{Type: "bind", Source: "/srv/data/new", Destination: "/new"},
		{Type: "bind", Source: "/srv/data/private", Destination: "/private", RW: true},
		{Type: "volume", Source: "/srv/data/named", Destination: "/volume"},
		{Type: "bind", Source: "/srv/data", Destination: "/whole", RW: true},
	}
	raw := `{"selected":[],"offered":["/old","/private","/volume","/whole"],"reviewed":["/private"]}`
	for _, tc := range []struct {
		folders []string
		labels  map[string]string
		want    []string
	}{
		{[]string{"/srv/data"}, nil, []string{"/old", "/new"}},
		{nil, nil, nil},
		{[]string{"/srv/data"}, map[string]string{"dockback.mounts.exclude": " /old, /private "}, []string{"/new", "/volume", "/whole"}},
	} {
		sel, _, _, _, _ := effectiveMountSelection(raw, ms, tc.folders, tc.labels)
		if !slices.Equal(sel, tc.want) {
			t.Errorf("got %v want %v", sel, tc.want)
		}
	}
	e := &Engine{Store: testStoreT(t), Log: func(string, string, string) {}}
	if err := e.Store.SetSetting(MountFoldersKey("one"), `["/srv/data"]`); err != nil {
		t.Fatal(err)
	}
	c := &dockercli.Container{Name: "fresh", Mounts: []dockercli.Mount{{Type: "bind", Source: "/srv/data/new", Destination: "/new"}}}
	if got, _ := e.InventorySelection("two", c); len(got) > 0 {
		t.Fatal("rule leaked to another server")
	}
	if got, _ := e.InventorySelection("one", c); !slices.Equal(got, []string{"/new"}) {
		t.Fatal(got)
	}
	if err := e.SetMountSelection("one", "fresh", []string{}, []string{"/new"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.InventorySelection("one", c); len(got) > 0 {
		t.Fatal("explicit checkbox exclusion lost")
	}
}

func TestMountFolderRunPreservesDatabaseAndSharedCopyRules(t *testing.T) {
	st := testStoreT(t)
	e := &Engine{Store: st, Log: func(string, string, string) {}}
	if err := st.SetSetting(MountFoldersKey("node"), `["/srv/apps"]`); err != nil {
		t.Fatal(err)
	}
	insp := types.ContainerJSON{ContainerJSONBase: &types.ContainerJSONBase{Name: "/web"}, Mounts: []types.MountPoint{
		{Type: "bind", Source: "/srv/apps/conf", Destination: "/conf"},
		{Type: "bind", Source: "/srv/apps/db", Destination: "/db", RW: true},
		{Type: "volume", Name: "persist", Destination: "/data", RW: true},
	}}
	for _, stack := range []bool{false, true} {
		opts := Options{NodeID: "node", ContainerID: "cid"}
		if stack {
			opts.SelectionEphemeral = true
			opts.IncludeMounts = []string{"/db"}
		}
		got, _, _ := e.selectMounts(context.Background(), nil, insp, opts, "test", "/db")
		if slices.Contains(got, "/conf") == stack || slices.Contains(got, "/db") || !slices.Contains(got, "/data") {
			t.Fatalf("stack=%v got=%v", stack, got)
		}
		if v, _ := st.GetSetting(MountSelectionKey("node", "web"), ""); v != "" {
			t.Fatal("rule became a permanent override", v)
		}
	}
}

func TestMountLabelOverridesFolderAndStaleSelection(t *testing.T) {
	e := &Engine{Store: testStoreT(t), Log: func(string, string, string) {}}
	labels := map[string]string{"dockback.mounts.exclude": " /private, /other "}
	c := &dockercli.Container{Name: "web", Labels: labels, Mounts: []dockercli.Mount{
		{Type: "bind", Source: "/srv/apps/private", Destination: "/private", RW: true},
		{Type: "bind", Source: "/srv/apps/public", Destination: "/public", RW: true},
	}}
	if err := e.SetMountSelection("node", "web", []string{"/private"}, []string{"/private", "/public"}); err != nil {
		t.Fatal(err)
	}
	insp := types.ContainerJSON{ContainerJSONBase: &types.ContainerJSONBase{Name: "/web"}, Config: &container.Config{Labels: labels}, Mounts: []types.MountPoint{
		{Type: "bind", Source: "/srv/apps/private", Destination: "/private", RW: true},
		{Type: "bind", Source: "/srv/apps/public", Destination: "/public", RW: true},
	}}
	for _, rule := range []string{"", `["/srv/apps"]`} {
		if err := e.Store.SetSetting(MountFoldersKey("node"), rule); err != nil {
			t.Fatal(err)
		}
		if got, ok := e.InventorySelection("node", c); !ok || !slices.Equal(got, []string{"/public"}) {
			t.Fatal(got, ok)
		}
		for _, opts := range []Options{{NodeID: "node"}, {NodeID: "node", IncludeMounts: []string{"/public", "/private"}}, {NodeID: "node", IncludeMounts: []string{"/public", "/private"}, SelectionEphemeral: true}} {
			got, _, skipped := e.selectMounts(context.Background(), nil, insp, opts, "test", "")
			if !slices.Equal(got, []string{"/public"}) || len(skipped) != 1 || skipped[0].Destination != "/private" {
				t.Fatal(got, skipped)
			}
		}
	}
}

func TestMountSelectionReportsWriteFailures(t *testing.T) {
	e := &Engine{Store: testStoreT(t)}
	e.Store.Close()
	for _, sel := range [][]string{nil, {}, {"/data"}} {
		if err := e.SetMountSelection("node", "web", sel, []string{"/data"}); err == nil {
			t.Fatal("reported success after database closed")
		}
	}
}
