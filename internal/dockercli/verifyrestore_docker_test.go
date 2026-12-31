package dockercli

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
)

// A drill's throwaway app must run inside the drill budget on a real daemon. The app
// reads its own cgroup limits and the restored file, and exits — failing the drill —
// unless every limit was applied and the data came back.
func TestADrillRunsInsideItsBudget(t *testing.T) {
	c := dockerForTest(t)
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
		t.Skip("the budget check reads cgroup v2 files")
	}
	const bootWaitSeconds = 3
	SetDrillBootWait(bootWaitSeconds)
	t.Cleanup(func() { SetDrillBootWait(0) })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	const expectedCPUMax = "200000 100000"
	insideBudget := `[ "$(cat /sys/fs/cgroup/pids.max)" = ` + strconv.Itoa(drillPidsLimit) + ` ] &&
		[ "$(cat /sys/fs/cgroup/memory.max)" = ` + strconv.Itoa(drillMemoryBytes) + ` ] &&
		[ "$(cat /sys/fs/cgroup/cpu.max)" = "` + expectedCPUMax + `" ] &&
		grep -q restored /data/probe && exec sleep 300; exit 3`
	inspect, err := json.Marshal(types.ContainerJSON{Config: &container.Config{Cmd: []string{"sh", "-c", insideBudget}}})
	if err != nil {
		t.Fatal(err)
	}

	summary, _, err := VerifyRestoreVolumes(ctx, c, sidecarRef(), inspect, []string{"/data"}, tarOf(t, map[string]string{"data/probe": "restored"}), nil)
	if err != nil {
		t.Fatalf("the drill failed inside its budget: %v", err)
	}
	t.Log(summary)
}

// A drill of a folder and of single files on a real daemon. The app checks that
// the folder's data came back, that each file is in place with its bytes, mode
// and owner (in a folder the image lacks, in one it has, and inside the restored
// folder), and that putting a file into /etc left /etc as it was. It exits,
// failing the drill, unless all of that holds.
func TestADrillPutsSingleFilesInPlaceBesideAFolder(t *testing.T) {
	c := dockerForTest(t)
	const bootWaitSeconds = 3
	SetDrillBootWait(bootWaitSeconds)
	t.Cleanup(func() { SetDrillBootWait(0) })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	const settings = "listen: 8080"
	allInPlace := `grep -q restored /data/probe &&
		[ "$(cat /settings/nested/app.yml)" = "` + settings + `" ] &&
		[ "$(stat -c '%a %u %g' /settings/nested/app.yml)" = "600 1000 1001" ] &&
		[ "$(cat /etc/app.conf)" = "` + settings + `" ] &&
		[ "$(stat -c '%a %u %g' /etc/app.conf)" = "644 0 0" ] &&
		[ "$(stat -c '%a %u %g' /etc)" = "755 0 0" ] &&
		[ "$(cat /data/inside.yml)" = "` + settings + `" ] &&
		exec sleep 300; exit 3`
	inspect, err := json.Marshal(types.ContainerJSON{Config: &container.Config{Cmd: []string{"sh", "-c", allInPlace}}})
	if err != nil {
		t.Fatal(err)
	}
	files := []DrillFile{
		{Destination: "/settings/nested/app.yml", Content: []byte(settings), Mode: 0o600, UID: 1000, GID: 1001},
		{Destination: "/etc/app.conf", Content: []byte(settings)},
		{Destination: "/data/inside.yml", Content: []byte(settings)},
	}

	summary, _, err := VerifyRestoreVolumes(ctx, c, sidecarRef(), inspect, []string{"/data"}, tarOf(t, map[string]string{"data/probe": "restored"}), files)
	if err != nil {
		t.Fatalf("the drill of a folder and three files failed: %v", err)
	}
	t.Log(summary)
}

// The same on a real daemon for a backup that holds one file and no folder:
// there is no volume payload to extract and no throwaway volume to make.
func TestADrillOfOneFileAndNoFolderBoots(t *testing.T) {
	c := dockerForTest(t)
	const bootWaitSeconds = 3
	SetDrillBootWait(bootWaitSeconds)
	t.Cleanup(func() { SetDrillBootWait(0) })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	fileInPlace := `[ "$(cat /config/app.yml)" = "listen: 8080" ] && exec sleep 300; exit 3`
	inspect, err := json.Marshal(types.ContainerJSON{Config: &container.Config{Cmd: []string{"sh", "-c", fileInPlace}}})
	if err != nil {
		t.Fatal(err)
	}
	files := []DrillFile{{Destination: "/config/app.yml", Content: []byte("listen: 8080"), Mode: 0o600}}

	summary, _, err := VerifyRestoreVolumes(ctx, c, sidecarRef(), inspect, nil, nil, files)
	if err != nil {
		t.Fatalf("the drill of one file failed: %v", err)
	}
	t.Log(summary)
}
