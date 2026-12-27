package backup

import (
	"context"
	"path"
	"strings"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/client"

	"dockback/internal/dockercli"
)

// Where a database container really keeps its data.
//
// What an image declares and where its mounts are do not always say. Immich's
// PostgreSQL image declares /var/lib/postgresql/<major>/docker, declares a volume
// at /var/lib/postgresql that holds that path, and keeps its cluster in neither:
// its entrypoint puts it inside the folder its Compose file mounts at
// /var/lib/postgresql/data. A capture that trusted the declaration took the live
// cluster's raw files as an ordinary mount, and a restore wrote them over the
// database it had just imported.
//
// The engine knows, so it is asked. A backup records its answer for a restore
// whose target cannot give one: a container that was only just created, or whose
// database is the thing that is broken.

// pgDataDirectoryQuery asks a running PostgreSQL where its cluster is.
const pgDataDirectoryQuery = "SHOW data_directory"

// engineDataDir is where a running PostgreSQL says its cluster is. "" for any
// other engine, and for one that is not running or does not answer.
func engineDataDir(ctx context.Context, cli *client.Client, containerID, engine string) string {
	if engine != "postgres" {
		return ""
	}
	out, err := dockercli.ExecCapture(ctx, cli, containerID, []string{"/bin/sh", "-c", pgReplayScript(nil, pgDataDirectoryQuery)})
	reported := strings.TrimSpace(string(out))
	if err != nil || !path.IsAbs(reported) {
		return ""
	}
	return path.Clean(reported)
}

// databaseDataDir is where a database container keeps its data: the engine's own
// answer when it gives one, else the answer a backup recorded, else what the
// image declares and the container's mounts suggest.
func databaseDataDir(ctx context.Context, cli *client.Client, containerID, engine, recorded string, env []string, mounts []types.MountPoint) string {
	if reported := engineDataDir(ctx, cli, containerID, engine); reported != "" {
		return reported
	}
	if path.IsAbs(recorded) {
		return path.Clean(recorded)
	}
	return dockercli.DatabaseDataDirOf(engine, env, mounts)
}
