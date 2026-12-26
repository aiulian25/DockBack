package backup

import (
	"context"
	"slices"
	"testing"

	"dockback/internal/dockercli"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
)

func TestReviewMountsPreservesLegacyAndDetachedChoices(t *testing.T) {
	ms := []dockercli.Mount{
		{Type: "bind", Source: "/srv/user", Destination: "/b", RW: true},
		{Type: "bind", Source: "/srv/secret", Destination: "/c"},
		{Type: "volume", Name: "app", Destination: "/a"},
		{Type: "bind", Source: "/var/run/docker.sock", Destination: "/var/run/docker.sock"},
	}
	raw := `["/a","/temporarily-absent"]`
	rows, err := ReviewMounts(raw, ms)
	if err != nil || len(rows) != 3 || rows[0].Choice != "include" || !rows[0].Remembered || rows[1].Choice != "exclude" || !rows[1].Remembered || rows[2].Choice != "auto" {
		t.Fatalf("%+v %v", rows, err)
	}
	saved, err := EditMountChoices(raw, ms, map[string]string{"/b": "include"})
	if err != nil {
		t.Fatal(err)
	}
	rows, _ = ReviewMounts(saved, ms)
	sel, _, _, _ := decodeSelection(saved)
	if !slices.Contains(sel, "/temporarily-absent") || !rows[0].Remembered || rows[1].Remembered || rows[1].Choice != "include" || rows[2].Choice != "auto" {
		t.Fatalf("%s %+v", saved, rows)
	}
	for _, changes := range []map[string]string{{"/var/run/docker.sock": "include"}, {"/b": "maybe"}, {"/missing": "exclude"}} {
		if _, err := EditMountChoices(saved, ms, changes); err == nil {
			t.Fatal(changes)
		}
	}
}

func TestMountReviewScheduledAndStackSelections(t *testing.T) {
	st := testStoreT(t)
	e := &Engine{Store: st, Log: func(string, string, string) {}}
	ms := []dockercli.Mount{{Type: "bind", Destination: "/conf", Source: "/srv/config"}, {Type: "bind", Destination: "/cache", Source: "/srv/cache", RW: true}, {Type: "volume", Destination: "/data", Name: "data"}}
	insp := types.ContainerJSON{ContainerJSONBase: &types.ContainerJSONBase{Name: "/app"}}
	for _, m := range ms {
		insp.Mounts = append(insp.Mounts, types.MountPoint{Destination: m.Destination, Source: m.Source, Name: m.Name, RW: m.RW})
	}
	insp.Mounts[0].Type = "bind"
	insp.Mounts[1].Type = "bind"
	insp.Mounts[2].Type = "volume"
	raw, err := EditMountChoices(`{"selected":[],"offered":["/data"]}`, ms, map[string]string{"/conf": "include", "/cache": "exclude", "/data": "auto"})
	if err != nil {
		t.Fatal(err)
	}
	key := MountSelectionKey("n", "app")
	if err = st.SetSetting(key, raw); err != nil {
		t.Fatal(err)
	}
	for _, stack := range []bool{false, true} {
		opts := Options{NodeID: "n", ContainerID: "cid"}
		if stack {
			opts.SelectionEphemeral = true
			opts.IncludeMounts = []string{}
		}
		got, _, skipped := e.selectMounts(context.Background(), nil, insp, opts, "test", "")
		if slices.Contains(got, "/conf") == stack || slices.Contains(got, "/cache") || !slices.Contains(got, "/data") {
			t.Fatalf("stack=%v mounts=%v", stack, got)
		}
		if skipped[len(skipped)-1].Reason != "excluded by mount review" {
			t.Fatal(skipped)
		}
		if after, _ := st.GetSetting(key, ""); after != raw {
			t.Fatal("run overwrote review")
		}
	}
}

func TestMountReviewExplicitChoiceOverridesRecoveryDefault(t *testing.T) {
	st := testStoreT(t)
	e := &Engine{Store: st, Log: func(string, string, string) {}}
	ms := []dockercli.Mount{{Type: "bind", Destination: "/data", Source: "/srv/uploads", RW: true}}
	insp := types.ContainerJSON{ContainerJSONBase: &types.ContainerJSONBase{Name: "/app"}, Config: &container.Config{Image: "ghcr.io/immich-app/immich-server:v2.5.6"}, Mounts: []types.MountPoint{{Type: "bind", Source: "/srv/uploads", Destination: "/data", RW: true}}}
	raw := ""
	for _, choice := range []string{"exclude", "auto", "include"} {
		var err error
		raw, err = EditMountChoices(raw, ms, map[string]string{"/data": choice})
		if err != nil {
			t.Fatal(err)
		}
		if err = st.SetSetting(MountSelectionKey("n", "app"), raw); err != nil {
			t.Fatal(err)
		}
		got, _, _ := e.selectMounts(context.Background(), nil, insp, Options{NodeID: "n", ContainerID: "cid"}, "test", "")
		if slices.Contains(got, "/data") != (choice != "exclude") {
			t.Fatalf("choice=%s mounts=%v", choice, got)
		}
	}
}
