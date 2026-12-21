package dockercli

import (
	"archive/tar"
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/volume"
)

// The failure matrix's links row against a real tar: a directory, and a
// directory two levels above a file, have become links into a volume the
// container mounts read-only. The restore must put the directories back, write
// nothing into that volume, and leave alone a link the backup does not hold.
func TestRestoreDoesNotWriteThroughALinkOnTheTarget(t *testing.T) {
	daemon := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	stamp := time.Now().Format("150405.000000")
	dataVolume, neighbourVolume := "dockback-test-links-data-"+stamp, "dockback-test-links-neighbour-"+stamp
	for _, name := range []string{dataVolume, neighbourVolume} {
		if _, err := daemon.VolumeCreate(ctx, volume.CreateOptions{Name: name}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = daemon.VolumeRemove(context.Background(), name, true) })
	}
	if err := ensureSidecar(ctx, daemon); err != nil {
		t.Fatal(err)
	}
	target, err := daemon.ContainerCreate(ctx,
		&container.Config{Image: sidecarRef(), Cmd: []string{"sleep", "300"}},
		&container.HostConfig{Binds: []string{dataVolume + ":/data", neighbourVolume + ":/neighbour:ro"}},
		nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeContainer(daemon, target.ID) })
	if err := daemon.ContainerStart(ctx, target.ID, container.StartOptions{}); err != nil {
		t.Fatal(err)
	}

	// The state before the restore, laid down with the same sidecar: a canary
	// in the neighbour, and four links in the data volume that point into it.
	before, _ := archiveOf(t, []archiveMember{
		{name: "neighbour/canary", typeflag: tar.TypeReg, body: "canary"},
		{name: "data/dir", typeflag: tar.TypeSymlink, linkname: "/neighbour"},
		{name: "data/deep", typeflag: tar.TypeSymlink, linkname: "/neighbour"},
		{name: "data/plain", typeflag: tar.TypeSymlink, linkname: "/neighbour/canary"},
		{name: "data/not-in-the-backup", typeflag: tar.TypeSymlink, linkname: "/neighbour"},
	})
	if err := UntarToVolumes(ctx, daemon, target.ID, bytes.NewReader(before)); err != nil {
		t.Fatalf("laying down the state before the restore: %v", err)
	}

	backup, _ := archiveOf(t, []archiveMember{
		{name: "data/", typeflag: tar.TypeDir},
		{name: "data/plain", typeflag: tar.TypeReg, body: "restored-plain"},
		{name: "data/dir/", typeflag: tar.TypeDir},
		{name: "data/dir/child", typeflag: tar.TypeReg, body: "restored-child"},
		// No directory members above this one, as in a filtered archive.
		{name: "data/deep/inner/file", typeflag: tar.TypeReg, body: "restored-deep"},
	})
	if err := UntarToVolumes(ctx, daemon, target.ID, bytes.NewReader(backup)); err != nil {
		t.Fatalf("restoring over the links: %v", err)
	}

	for script, want := range map[string]string{
		"ls -A /neighbour":                    "canary",
		"cat /neighbour/canary":               "canary",
		"stat -c %F /data/dir":                "directory",
		"cat /data/dir/child":                 "restored-child",
		"stat -c %F /data/deep":               "directory",
		"cat /data/deep/inner/file":           "restored-deep",
		"stat -c %F /data/plain":              "regular file",
		"cat /data/plain":                     "restored-plain",
		"readlink /data/not-in-the-backup":    "/neighbour",
		"stat -c %F /data/not-in-the-backup":  "symbolic link",
		"find /data -type l | wc -l":          "1",
		"find /neighbour -mindepth 1 | wc -l": "1",
	} {
		out, err := CaptureSidecarRO(ctx, daemon, target.ID, []string{"/bin/sh", "-c", script})
		if err != nil {
			t.Fatalf("%s: %v", script, err)
		}
		if got := strings.TrimSpace(string(out)); got != want {
			t.Errorf("%s = %q, want %q", script, got, want)
		}
	}
}

// The escape this guards against, through the real restore: the workload has
// left "c -> /neighbour" in its own volume, and a forged archive makes "b -> c"
// and writes "b/evil". Both busybox and GNU tar create "b -> c" at once and
// wrote "evil" into the read-only neighbour, exiting 0.
func TestRestoreRefusesAMemberBelowALinkTheArchiveMakes(t *testing.T) {
	daemon := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	stamp := time.Now().Format("150405.000000")
	dataVolume, neighbourVolume := "dockback-test-archivelink-data-"+stamp, "dockback-test-archivelink-neighbour-"+stamp
	for _, name := range []string{dataVolume, neighbourVolume} {
		if _, err := daemon.VolumeCreate(ctx, volume.CreateOptions{Name: name}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = daemon.VolumeRemove(context.Background(), name, true) })
	}
	if err := ensureSidecar(ctx, daemon); err != nil {
		t.Fatal(err)
	}
	target, err := daemon.ContainerCreate(ctx,
		&container.Config{Image: sidecarRef(), Cmd: []string{"sleep", "300"}},
		&container.HostConfig{Binds: []string{dataVolume + ":/data", neighbourVolume + ":/neighbour:ro"}},
		nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeContainer(daemon, target.ID) })
	if err := daemon.ContainerStart(ctx, target.ID, container.StartOptions{}); err != nil {
		t.Fatal(err)
	}

	before, _ := archiveOf(t, []archiveMember{
		{name: "neighbour/canary", typeflag: tar.TypeReg, body: "canary"},
		{name: "data/c", typeflag: tar.TypeSymlink, linkname: "/neighbour"},
	})
	if err := UntarToVolumes(ctx, daemon, target.ID, bytes.NewReader(before)); err != nil {
		t.Fatalf("laying down the workload's link: %v", err)
	}

	forged, _ := archiveOf(t, []archiveMember{
		{name: "data/", typeflag: tar.TypeDir},
		{name: "data/b", typeflag: tar.TypeSymlink, linkname: "c"},
		{name: "data/b/evil", typeflag: tar.TypeReg, body: "archive-written"},
	})
	err = UntarToVolumes(ctx, daemon, target.ID, bytes.NewReader(forged))
	if err == nil || !strings.Contains(err.Error(), "a link the same archive creates") {
		t.Fatalf("want the forged archive refused, got %v", err)
	}
	out, err := CaptureSidecarRO(ctx, daemon, target.ID, []string{"/bin/sh", "-c", "ls -A /neighbour"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != "canary" {
		t.Fatalf("the read-only neighbour now holds %q", got)
	}
}
