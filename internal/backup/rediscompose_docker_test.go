package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/volume"

	"dockback/internal/dockercli"
)

// Exercise Compose's real automatic override discovery, including the case
// where the original project has no declared storage for the service.
// A small local image stands in for the broker. No registry access is needed.
func TestRedisComposeDownUpKeepsVolume(t *testing.T) {
	cli := redactionClient(t)
	docker := composeOnThisMachine(t)
	ctx, cancel := context.WithTimeout(context.Background(), composeTestTimeout)
	defer cancel()
	if _, _, err := cli.ImageInspectWithRaw(ctx, redactionTestImage); err != nil {
		t.Skipf("local test image %s unavailable: %v", redactionTestImage, err)
	}
	project := "dockback-cycle-" + newID()
	dir := filepath.Join(t.TempDir(), project)
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	primary := []byte(fmt.Sprintf("name: %s\nservices:\n  broker:\n    image: %s\n    pull_policy: never\n    command: [sleep, '300']\n", project, redactionTestImage))
	file := filepath.Join(dir, "compose.yml")
	if err := os.WriteFile(file, primary, 0o600); err != nil {
		t.Fatal(err)
	}
	broker := &stackService{service: "broker"}
	raw, err := json.Marshal(redisInspectFixture(false))
	if err != nil {
		t.Fatal(err)
	}
	patched, _, err := prepareRedisVolume(raw, &Manifest{Databases: []DBDump{{Engine: "redis"}}},
		RestoreOptions{Database: true, ReconstructHost: true, redisVolume: &broker.redisVolume})
	if err != nil {
		t.Fatal(err)
	}
	var insp types.ContainerJSON
	if err := json.Unmarshal(patched, &insp); err != nil {
		t.Fatal(err)
	}
	name := insp.HostConfig.Mounts[0].Source
	if _, err := cli.VolumeCreate(ctx, volume.CreateOptions{Name: name}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := cli.VolumeRemove(context.Background(), name, false); err != nil {
			t.Error(err)
		}
	})
	inVolume(t, cli, name, "echo original > /config/marker")
	res := &dockercli.HostReconstructResult{Dir: dir, Path: file, Owner: fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())}
	layout := &stackFolderLayout{Primary: primary, PrimaryOriginal: true}
	e := &Engine{Log: func(string, string, string) {}}
	publish := func() error {
		return e.restoreRedisOverride(ctx, cli, res, layout, []*stackService{broker}, false, nil, "")
	}
	// Existing operator files must not be displaced or masked by another
	// default filename. This also covers a hand-edited DockBack override.
	for _, alt := range []string{"docker-compose.override.yml", redisOverrideName} {
		existing := filepath.Join(dir, alt)
		if err := os.WriteFile(existing, []byte("# user content\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := publish(); err == nil {
			t.Fatal("existing override was ignored")
		}
		if b, err := os.ReadFile(existing); err != nil || string(b) != "# user content\n" {
			t.Fatal("existing override changed")
		}
		if err := os.Remove(existing); err != nil {
			t.Fatal(err)
		}
	}
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(file); err != nil || !bytes.Equal(b, primary) {
		t.Fatal("original project changed")
	}
	if st, err := os.Stat(filepath.Join(dir, redisOverrideName)); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatal("override missing or wrong mode")
	}
	compose := func(ctx context.Context, args ...string) string {
		cmd := exec.CommandContext(ctx, docker, append([]string{"compose"}, args...)...)
		cmd.Dir = dir
		// Compose treats an empty COMPOSE_FILE as a path. Leave it unset
		// so the CLI discovers the original and override by itself.
		for _, entry := range cmd.Environ() {
			if !strings.HasPrefix(entry, "COMPOSE_") {
				cmd.Env = append(cmd.Env, entry)
			}
		}
		cmd.Env = append(cmd.Env, "COMPOSE_PROJECT_NAME="+project)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("compose %v: %s (%v)", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		compose(stop, "down")
	})
	compose(ctx, "up", "-d")
	if got := compose(ctx, "exec", "-T", "broker", "cat", "/data/marker"); got != "original" {
		t.Fatalf("initial data: %q", got)
	}
	compose(ctx, "exec", "-T", "broker", "sh", "-c", "echo new > /data/written")
	compose(ctx, "down")
	compose(ctx, "up", "-d")
	if got := compose(ctx, "exec", "-T", "broker", "cat", "/data/marker", "/data/written"); got != "original\nnew" {
		t.Fatalf("data after teardown: %q", got)
	}
}
