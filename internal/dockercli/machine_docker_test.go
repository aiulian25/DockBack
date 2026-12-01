package dockercli

import (
	"context"
	"testing"
	"time"
)

// ADV-06: the hardware probe runs with no network and a reduced capability set. It
// must still see the machine: this runs it against a real daemon.
func TestMachineProbeWorksConfined(t *testing.T) {
	cli := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	info, err := ProbeMachine(ctx, cli)
	if err != nil {
		t.Fatalf("the confined probe failed: %v", err)
	}
	if info.CPU.Model == "" || info.Memory.TotalBytes == 0 {
		t.Errorf("the probe must still read the CPU and memory: cpu=%+v memory=%+v", info.CPU, info.Memory)
	}
	if len(info.Disks) == 0 && len(info.Filesystems) == 0 {
		t.Error("the probe must still see storage")
	}
	if len(info.Nets) == 0 {
		t.Error("the probe must still list the host's network interfaces, with no network of its own")
	}
}
