package backup

import (
	"context"
	"fmt"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/client"
)

// What a restore must know before it overwrites anything (FIX-076). Each of
// these used to read "no answer" as the harmless answer: a container that could
// not be inspected was taken to be absent, so no safety snapshot was made, or to
// be stopped, so it was written under while it ran. Here "no answer" is its own
// case, and it stops the restore before the first write.

// targetPresent says whether the container a restore will overwrite exists. Only
// the daemon saying "no such container" is absence.
func targetPresent(ctx context.Context, cli *client.Client, containerID, name string) (bool, error) {
	_, err := cli.ContainerInspect(ctx, containerID)
	if err == nil {
		return true, nil
	}
	if client.IsErrNotFound(err) {
		return false, nil
	}
	return false, fmt.Errorf("could not check whether %s exists, so its safety snapshot could not be taken; nothing was changed: %w", name, err)
}

// knownWriterState says whether the container that owns the data about to be
// written is running, from an inspect result. A container that is gone has no
// writer. An inspect that failed, or that came back without a state, is not
// known to be stopped, and is refused.
func knownWriterState(inspected types.ContainerJSON, inspectErr error, name string) (running bool, err error) {
	if inspectErr != nil && client.IsErrNotFound(inspectErr) {
		return false, nil
	}
	if inspectErr != nil {
		return false, fmt.Errorf("could not check whether %s is running, so its data was not written under it: %w", name, inspectErr)
	}
	// A failed or cut-short answer leaves the embedded base unset.
	if inspected.ContainerJSONBase == nil || inspected.State == nil {
		return false, fmt.Errorf("the node did not say whether %s is running, so its data was not written under it", name)
	}
	return inspected.State.Running, nil
}

// requireUsableSnapshot refuses a safety snapshot that is not known to restore.
// A backup run returns without error once its archive is stored: whether that
// archive reads back is a separate verdict on its row, and a snapshot that failed
// it, or has none, is not a way back.
func (e *Engine) requireUsableSnapshot(snapshotID string) error {
	snapshot, err := e.Store.GetBackup(snapshotID)
	if err != nil {
		return fmt.Errorf("the pre-restore safety snapshot (%s) could not be read back from the catalog; aborting to avoid an unreversible overwrite: %w", short(snapshotID), err)
	}
	if snapshot.Verified != verifiedOK {
		return fmt.Errorf("the pre-restore safety snapshot (%s) did not verify (%s), so it is not a way back; aborting before anything is overwritten", short(snapshotID), verdictName(snapshot.Verified))
	}
	return nil
}

// verdictName is a verification verdict as a message names it.
func verdictName(verified string) string {
	if verified == "" {
		return "no verdict was saved"
	}
	return "verdict: " + verified
}
