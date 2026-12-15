package dockercli

import (
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
)

// Reading how much room a host path actually has (#37).
//
// R5 §3: a 58 GB library restored onto a host whose root filesystem had 74 GB
// free would have "worked" and left ~16 GB for the seventeen other containers
// sharing that disk. The same host had 2.2 TB free on /mnt/data. So the question
// is never "how much room does this host have" — it is "how much room does the
// filesystem THIS path lives on have", and only df can answer that.

// FSUsage describes the filesystem a host path resolves to.
type FSUsage struct {
	// Filesystem is the device or source as df reports it: what makes two paths
	// on one host different answers. Where the host mounts it is not known to a
	// helper that is given one folder, and is not reported.
	Filesystem string
	// FreeBytes is space available to an unprivileged writer, which is what a
	// restore actually gets: it excludes the root-reserved blocks that make
	// "free" and "available" different numbers.
	FreeBytes int64
	// TotalBytes is the filesystem's size, used to scale the safety margin.
	TotalBytes int64
}

// dfCommand asks for POSIX output in 1 KiB units.
//
// Not -B1. Byte units are a GNU extension that BusyBox happens to accept in the
// default sidecar image but is not required to, and an operator may point
// DOCKBACK_SIDECAR_IMAGE at anything. -Pk is POSIX and universal, and a kibibyte
// of granularity does not change any decision made about gigabytes.
const dfCommand = "df -Pk"

// daemonOwnFile is a file the daemon keeps in its data root for every container
// and mounts into it, so a helper that is given nothing still has one path on
// that filesystem.
const daemonOwnFile = "/etc/hostname"

// FSFreeBytes reports the filesystem backing a host path.
//
// The helper is given that path and nothing else of the host, read-only, and
// runs as nobody. The path need not exist yet — a restore asks about a
// directory it has not created — and a check must not create it. The helper is
// then given the nearest folder above it that the host has, which is on the
// same filesystem as the path would be unless something else gets mounted in
// between; that is the right answer for the question being asked.
func FSFreeBytes(ctx context.Context, c *client.Client, hostPath string) (FSUsage, error) {
	clean := strings.TrimSpace(hostPath)
	if !strings.HasPrefix(clean, "/") {
		return FSUsage{}, fmt.Errorf("free-space probe needs an absolute path, got %q", hostPath)
	}
	if strings.ContainsAny(clean, "\n\r\x00") {
		return FSUsage{}, fmt.Errorf("free-space probe refused path %q", hostPath)
	}

	ctx, cancel := context.WithTimeout(ctx, hostProbeTimeout)
	defer cancel()
	if err := ensureSidecar(ctx, c); err != nil {
		return FSUsage{}, err
	}
	id, _, err := createGivenNearest(ctx, lookerCreator(c), path.Clean(clean))
	if err != nil {
		return FSUsage{}, fmt.Errorf("free-space probe sidecar create: %w", err)
	}
	if id == "" {
		return FSUsage{}, fmt.Errorf("free-space probe found no folder at or above %q", hostPath)
	}
	defer removeContainer(c, id)
	return freeBytesAt(ctx, c, id, hostLookFirst)
}

// DaemonStoreFreeBytes reports the filesystem the daemon keeps its own files on:
// its volumes, unless they were put on another disk than the rest of its data
// root.
//
// The helper is given nothing of the host. The data root holds every volume
// there is, which is not a thing to hand to a helper for the sake of one
// number, so it asks about the one file the daemon places in every container
// from that same data root.
func DaemonStoreFreeBytes(ctx context.Context, c *client.Client) (FSUsage, error) {
	ctx, cancel := context.WithTimeout(ctx, hostProbeTimeout)
	defer cancel()
	if err := ensureSidecar(ctx, c); err != nil {
		return FSUsage{}, err
	}
	id, err := lookerCreator(c)(ctx, nil)
	if err != nil {
		return FSUsage{}, fmt.Errorf("free-space probe sidecar create: %w", err)
	}
	defer removeContainer(c, id)
	return freeBytesAt(ctx, c, id, daemonOwnFile)
}

// freeBytesAt starts a helper and asks df about one path inside it.
func freeBytesAt(ctx context.Context, c *client.Client, id, inHelper string) (FSUsage, error) {
	if err := c.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
		return FSUsage{}, fmt.Errorf("free-space probe sidecar start: %w", err)
	}
	out, err := ExecCapture(ctx, c, id, []string{"sh", "-c", dfCommand + " " + shQuote(inHelper)})
	if err != nil {
		return FSUsage{}, fmt.Errorf("free-space probe: %w", err)
	}
	return parseDFOutput(string(out))
}

// parseDFOutput reads one df -Pk report.
//
// Fields are counted from the END. A device name can contain spaces (an NFS or
// CIFS export routinely does), and only the five trailing columns are fixed, so
// splitting from the left would mis-assign every number on exactly the hosts
// R5 §3 is about. The last column is where the helper sees the filesystem, which
// says nothing about the host, and is not read.
func parseDFOutput(out string) (FSUsage, error) {
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 6 || strings.EqualFold(fields[0], "Filesystem") {
			continue
		}
		n := len(fields)
		avail, aerr := parseDFBlocks(fields[n-3])
		total, terr := parseDFBlocks(fields[n-5])
		if aerr != nil {
			// df prints "-" for a filesystem that cannot report a size (some
			// network and pseudo filesystems). Unknown is not zero, and it is not
			// "plenty" either — say so rather than let a caller compare against a
			// number that means nothing.
			return FSUsage{}, fmt.Errorf("filesystem reports no available-space figure (%q)", fields[n-3])
		}
		if terr != nil {
			total = 0
		}
		return FSUsage{
			Filesystem: strings.Join(fields[:n-5], " "),
			FreeBytes:  avail,
			TotalBytes: total,
		}, nil
	}
	return FSUsage{}, fmt.Errorf("could not read a filesystem report from df output")
}

// parseDFBlocks converts one df -Pk column to bytes.
func parseDFBlocks(field string) (int64, error) {
	blocks, err := strconv.ParseInt(strings.TrimSpace(field), 10, 64)
	if err != nil || blocks < 0 {
		return 0, fmt.Errorf("not a block count: %q", field)
	}
	return blocks * 1024, nil
}

// DockerRootDir is where the daemon keeps its volumes and images.
//
// A clone gets fresh named volumes rather than the source's bind paths, so this
// is where its data actually lands — asking about the recorded bind sources
// would measure a disk the clone never touches. DaemonStoreFreeBytes measures it.
func DockerRootDir(ctx context.Context, c *client.Client) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	info, err := c.Info(ctx)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(info.DockerRootDir) == "" {
		return "", fmt.Errorf("the daemon reports no data root")
	}
	return info.DockerRootDir, nil
}
