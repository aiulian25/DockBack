package dockercli

import (
	"context"
	"io"

	"github.com/docker/docker/client"
)

// VerifyRestoreVolumes drills one container alone, as a drill of a container
// that depends on nothing does: start it, judge its boot, remove it.
func VerifyRestoreVolumes(ctx context.Context, c *client.Client, image string, inspectJSON []byte, dests []string, volTar io.Reader, files []DrillFile) (string, []string, error) {
	app, err := StartDrillApp(ctx, c, DrillApp{Image: image, InspectJSON: inspectJSON, Directories: dests, Payload: volTar, Files: files})
	if err != nil {
		return "", nil, err
	}
	defer app.Remove()
	summary, err := WaitDrillBoot(ctx, c, app.ID)
	return summary, app.Env, err
}
