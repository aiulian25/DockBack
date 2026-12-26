package backup

import (
	"slices"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
)

func TestDestinationIdentityPrefersTheDestinationAndExplicitPin(t *testing.T) {
	for _, tc := range []struct {
		name, user, pin string
		env             []string
		want            string
	}{
		{"target numeric user and group", "1234:2345", "", nil, "1234:2345"},
		{"target env changed", "", "", []string{"PUID=3456", "PGID=4567"}, "3456:4567"},
		{"root entrypoint drops privileges", "0", "", []string{"PUID=3456", "PGID=4567"}, "3456:4567"},
		{"root with explicit group still drops privileges", "root:root", "", []string{"PUID=3456", "PGID=4567"}, "3456:4567"},
		{"data pin cannot replace a live env identity", "", "5678:6789", []string{"PUID=3456", "PGID=4567"}, "3456:4567"},
		{"data pin cannot replace a live numeric user", "1234:2345", "5678:6789", nil, "1234:2345"},
		{"pin supplies otherwise undeclared identity", "", "5678:6789", nil, "5678:6789"},
		{"explicit nonroot user beats env", "1234:2345", "", []string{"PUID=3456", "PGID=4567"}, "1234:2345"},
		{"named destination user is resolved on destination", "app:media", "", nil, "app:media"},
		{"unknown is not a source-owner guess", "", "", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := destinationUser(types.ContainerJSON{Config: &container.Config{User: tc.user, Env: tc.env}}, tc.pin)
			if got != tc.want {
				t.Fatalf("user = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPermissionAdviceUsesLiveDestinationBinds(t *testing.T) {
	target := types.ContainerJSON{Mounts: []types.MountPoint{
		{Type: mount.TypeBind, Source: "/new/project/data", Destination: "/data", RW: true},
		{Type: mount.TypeBind, Source: "/different/secrets", Destination: "/data/secrets", RW: false},
		{Type: mount.TypeVolume, Name: "nested", Source: "/var/lib/docker/volumes/nested/_data", Destination: "/data/nested", RW: true},
		{Type: mount.TypeVolume, Name: "named", Source: "/var/lib/docker/volumes/named/_data", Destination: "/config", RW: false},
	}}
	if got := liveHostPath(target, "/data/file"); got != "/new/project/data/file" {
		t.Fatalf("path = %q", got)
	}
	if got := liveHostPath(target, "/data/secrets/key"); got != "/different/secrets/key" {
		t.Fatalf("nested path = %q", got)
	}
	if got := liveHostPath(target, "/config"); got != "" {
		t.Fatalf("volume path must not suggest a Docker internal host path: %q", got)
	}
	if got := liveHostPath(target, "/data/nested/file"); got != "" {
		t.Fatalf("nested volume hides the ancestor bind: %q", got)
	}
	man := &Manifest{Volumes: []VolumeRef{{Destination: "/data"}, {Destination: "/config"}}}
	if got := writableOnDestination(man, target); !slices.Equal(got, []string{"/data"}) {
		t.Fatalf("writable = %v; live read-only volume must be excluded even from an old manifest", got)
	}
	man.Volumes[0].ReadOnly = true
	if got := writableOnDestination(man, target); !slices.Equal(got, []string{"/data"}) {
		t.Fatalf("destination RW must override source RO: %v", got)
	}
}
