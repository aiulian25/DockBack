package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"go.yaml.in/yaml/v3"

	"dockback/internal/dockercli"
)

func redisInspectFixture(anonymous bool) types.ContainerJSON {
	insp := types.ContainerJSON{
		ContainerJSONBase: &types.ContainerJSONBase{HostConfig: &container.HostConfig{}},
		Config:            &container.Config{Image: "valkey/valkey:9", Env: []string{"EXAMPLE=keep"}},
	}
	if anonymous {
		insp.Config.Image = "redis:7-alpine"
		insp.Config.Volumes = map[string]struct{}{"/data": {}}
		insp.Mounts = []types.MountPoint{{Type: mount.TypeVolume, Name: strings.Repeat("b", 64), Destination: "/data", Driver: "local", RW: true}}
	}
	return insp
}

func TestRedisComposeVolumeSurvivesRecreate(t *testing.T) {
	for _, anonymous := range []bool{true, false} {
		src := redisInspectFixture(anonymous)
		raw, err := json.Marshal(src)
		if err != nil {
			t.Fatal(err)
		}
		man := &Manifest{Image: src.Config.Image, Databases: []DBDump{{Engine: "redis"}}}
		var volume string
		opts := RestoreOptions{ReconstructHost: true, Database: true, redisVolume: &volume}
		out, old, err := prepareRedisVolume(raw, man, opts)
		if err != nil {
			t.Fatal(err)
		}
		if anonymous && old != src.Mounts[0].Name || !anonymous && old != "" {
			t.Fatalf("wrong detached volume %q", old)
		}
		var created types.ContainerJSON
		if err := json.Unmarshal(out, &created); err != nil {
			t.Fatal(err)
		}
		if len(created.HostConfig.Mounts) != 1 || !dockercli.ValidVolumeName(volume) || volume == old || created.Config.Env[0] != "EXAMPLE=keep" {
			t.Fatalf("unexpected broker volume %q or changed environment", volume)
		}
		m := created.HostConfig.Mounts[0]
		if m.Type != mount.TypeVolume || m.Target != "/data" || m.Source != volume || m.ReadOnly {
			t.Fatalf("wrong mount %+v", m)
		}
		if _, ok := redisNeedsVolume(created, "/data"); ok {
			t.Fatal("a second recovery must keep the already named mount")
		}
		if _, _, err := prepareRedisVolume(raw, man, opts); err != nil || volume == m.Source {
			t.Fatal("independent recoveries must not share storage")
		}
	}
}

func TestRedisComposePreservesExplicitStorage(t *testing.T) {
	for name, change := range map[string]func(*types.ContainerJSON){
		"bind":  func(i *types.ContainerJSON) { i.HostConfig.Binds = []string{"/srv/db:/data:rw"} },
		"named": func(i *types.ContainerJSON) { i.Mounts[0].Name = "paperless_redisdata" },
		"explicit hex": func(i *types.ContainerJSON) {
			i.HostConfig.Mounts = []mount.Mount{{Type: mount.TypeVolume, Source: i.Mounts[0].Name, Target: "/data"}}
		},
		"volume with custom driver": func(i *types.ContainerJSON) { i.Mounts[0].Driver = "plugin" },
		"read-only":                 func(i *types.ContainerJSON) { i.Mounts[0].RW = false },
		"parent":                    func(i *types.ContainerJSON) { i.Mounts[0].Destination = "/" },
		"nested":                    func(i *types.ContainerJSON) { i.Mounts[0].Destination = "/data/appendonlydir" },
		"tmpfs":                     func(i *types.ContainerJSON) { i.HostConfig.Tmpfs = map[string]string{"/data": "rw"} },
		"shared":                    func(i *types.ContainerJSON) { i.HostConfig.VolumesFrom = []string{"other"} },
		"read-only layer":           func(i *types.ContainerJSON) { i.HostConfig.ReadonlyRootfs = true },
	} {
		t.Run(name, func(t *testing.T) {
			i := redisInspectFixture(true)
			change(&i)
			if _, ok := redisNeedsVolume(i, "/data"); ok {
				t.Fatal("explicit or constrained storage changed")
			}
		})
	}
}

func TestRedisComposeOnlyFullStackRecovery(t *testing.T) {
	man := &Manifest{Databases: []DBDump{{Engine: "redis"}}}
	src := []byte("not needed")
	var name string
	for _, opts := range []RestoreOptions{
		{Database: true, ReconstructHost: true},
		{Database: true, redisVolume: &name},
		{ReconstructHost: true, redisVolume: &name},
		{Database: true, ReconstructHost: true, redisVolume: &name, rollback: true},
		{Database: true, ReconstructHost: true, redisVolume: &name, AsName: "clone"},
		{Database: true, ReconstructHost: true, redisVolume: &name, FilesOnly: true},
	} {
		got, detached, err := prepareRedisVolume(src, man, opts)
		if err != nil || !bytes.Equal(got, src) || detached != "" || name != "" {
			t.Fatal("unexpected change to unrelated restore")
		}
	}
}

func TestRedisComposeOverrideMapsOnlyPromotedServices(t *testing.T) {
	want := map[string]string{"cache": "dockback-redis-1", "redis": "dockback-redis-2"}
	raw, err := redisOverride(want)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]struct{ Volumes []string }
		Volumes  map[string]struct{ External bool }
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Services) != len(want) || len(doc.Volumes) != len(want) {
		t.Fatal(string(raw))
	}
	for s, n := range want {
		if !doc.Volumes[n].External || len(doc.Services[s].Volumes) != 1 || doc.Services[s].Volumes[0] != n+":/data" {
			t.Fatal(string(raw))
		}
	}
}

func TestRedisComposeOverrideDoesNotReplaceExistingInputs(t *testing.T) {
	layout := &stackFolderLayout{PrimaryOriginal: true}
	res := &dockercli.HostReconstructResult{Path: "/srv/app/compose.yml"}
	order := []*stackService{{service: "redis", redisVolume: "dockback-redis-1"}}
	e := &Engine{Log: func(string, string, string) {}}
	for _, ordered := range []bool{false, true} {
		err := e.restoreRedisOverride(context.Background(), nil, res, layout, order, ordered, []byte("COMPOSE_FILE=custom.yml\n"), "")
		if err == nil || layout.Override != "" {
			t.Fatal("an explicit Compose selection must not silently lose the volume")
		}
	}
}

func TestRedisComposeCheckStorageDrift(t *testing.T) {
	for _, tc := range []struct {
		volumes []any
		unsafe  bool
	}{
		{nil, false},
		{[]any{"./other:/database:ro", "cache:/tmp/cache"}, false},
		{[]any{"new-volume:/data:rw"}, true},
		{[]any{"/data"}, true},
		{[]any{"config:/data/keys"}, true},
		{[]any{map[string]any{"type": "bind", "source": "/srv/store", "target": "/data"}}, true},
		{[]any{map[string]any{"target": "/data-other"}}, false},
		{[]any{"v:${LOCATION}"}, true},
	} {
		if got := declaresRedisStorage(tc.volumes); got != tc.unsafe {
			t.Fatalf("%v: unsafe=%t", tc.volumes, got)
		}
	}
}
