// Reading one small configuration file off a node's host filesystem.
//
// The read-only twin of WriteHostFile, and what lets the genuine compose file
// and the stack's .env (F57/F231) be captured from EVERY node rather than only
// from the ones reached over SSH.
//
// The SSH-only restriction those features shipped with was described as a
// boundary — "the socket-proxy transports deliberately can't read host files" —
// but that has not been true for some time. The Machine page binds / read-only
// to read /proc and /sys, the bind-source probe binds mount sources to tell what
// they are, and the stack reconstruction binds a host directory read-WRITE to
// put a compose file in it. All three work on every transport, because the
// socket-proxy permits container create and a bind is just part of that request.
//
// What the restriction actually cost was the .env: a cross-host restore of a
// socket-proxy node reconstructed a compose file with every value inlined and
// had no .env to remap, so `docker compose up` afterwards put the old machine's
// address straight back. This closes that, under the same path grammar, the same
// size cap, and the same "lands in the encrypted archive, never the manifest"
// rule the SSH path already followed.
package dockercli

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strconv"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
)

const (
	// The file itself, READ-ONLY, and nothing else of the host (SP-4). It is
	// bound through the mount API, which refuses a missing source instead of
	// creating it: a read has no business creating anything, and a recorded
	// compose path that has gone stale must not leave an empty directory behind.
	// The host's root used to be bound here to get that same property.
	hostReadMount    = "/dockback-hostread"
	hostReadTimeout  = 2 * time.Minute
	hostReadLifetime = "120"
)

// errNoSuchHostFile is a read of a path the host does not have. Worded as the
// shell words it, because that is what the reader over SSH returns and what
// callers match on to stay quiet about a stack that simply has no .env.
var errNoSuchHostFile = errors.New("no such file or directory")

// ReadHostFile returns the contents of one small file on a node's host
// filesystem, read through a short-lived, unprivileged, read-only sidecar.
//
// The path goes through ValidateFetchPath — the SAME grammar the SSH reader
// enforces — so it is absolute, free of ".." and of every shell metacharacter,
// and length-bounded. maxBytes is clamped to MaxComposeFetchBytes and applied
// INSIDE the container by head, so a file that turns out to be enormous is never
// carried into this process to be measured and discarded.
//
// A missing file comes back as an error carrying the shell's own "no such file
// or directory", which callers match on to stay quiet about the ordinary case of
// a stack that simply has no .env.
func ReadHostFile(ctx context.Context, c *client.Client, hostPath string, maxBytes int64) ([]byte, error) {
	if err := ValidateFetchPath(hostPath); err != nil {
		return nil, err
	}
	if maxBytes <= 0 || maxBytes > MaxComposeFetchBytes {
		maxBytes = MaxComposeFetchBytes
	}
	ctx, cancel := context.WithTimeout(ctx, hostReadTimeout)
	defer cancel()

	if err := ensureSidecar(ctx, c); err != nil {
		return nil, err
	}
	file := hostLook{asked: hostPath, source: path.Clean(hostPath), target: hostReadMount}
	id, _, _, err := createGivenOnly(ctx, fileReaderCreator(c), []hostLook{file})
	if err != nil {
		return nil, fmt.Errorf("host-read sidecar create: %w", err)
	}
	if id == "" {
		return nil, fmt.Errorf("%s: %w", hostPath, errNoSuchHostFile)
	}
	defer removeContainer(c, id)
	if err := c.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
		return nil, fmt.Errorf("host-read sidecar start: %w", err)
	}

	out, err := ExecCapture(ctx, c, id, hostReadCommand(maxBytes))
	if err != nil {
		return nil, err
	}
	// One byte over the cap is how the read distinguishes "exactly at the limit"
	// from "truncated", so a file at the boundary is returned and one past it is
	// refused rather than silently cut short.
	if int64(len(out)) > maxBytes {
		return nil, fmt.Errorf("%s is larger than the %d byte limit for a captured configuration file", hostPath, maxBytes)
	}
	return out, nil
}

// fileReaderCreator creates helpers that read one file whoever owns it, which
// takes the file capabilities every helper has and a looking helper has not.
func fileReaderCreator(c *client.Client) helperCreator {
	return func(ctx context.Context, mounts []mount.Mount) (string, error) {
		created, err := c.ContainerCreate(ctx,
			&container.Config{Image: sidecarRef(), Cmd: []string{"sleep", hostReadLifetime}, Labels: sidecarLabels()},
			confineHelper(&container.HostConfig{Mounts: mounts}), nil, nil, "")
		return created.ID, err
	}
}

// hostReadCommand bounds the read at the source. It names the mount point and
// no host path, so no path reaches a shell. Split out so the cap is testable
// without a daemon.
func hostReadCommand(maxBytes int64) []string {
	return []string{"head", "-c", strconv.FormatInt(maxBytes+1, 10), hostReadMount}
}
