package dockercli

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
)

// stopTestKillSignal ends the test container at once: its only process ignores the
// default stop signal, and waiting out the grace period proves nothing here.
const stopTestKillSignal = "SIGKILL"

// DBC-010, against a real daemon: a container somebody else stopped first is
// reported as already stopped and is left exactly as they left it, and a running
// one is reported as stopped by this request.
func TestARealDaemonSaysWhetherThereWasAnythingToStop(t *testing.T) {
	c := dockerForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	name := fmt.Sprintf("dback-stop-answer-%d", time.Now().UnixNano())
	created, err := c.ContainerCreate(ctx, &container.Config{
		Image: "alpine:3.20", Cmd: []string{"sleep", "300"}, StopSignal: stopTestKillSignal,
	}, &container.HostConfig{}, nil, nil, name)
	if err != nil {
		t.Skipf("could not create the container (image alpine:3.20 not present?): %v", err)
	}
	t.Cleanup(func() {
		_ = c.ContainerRemove(context.Background(), created.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
	})
	if err := c.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		t.Fatal(err)
	}

	if err := c.ContainerStop(ctx, created.ID, container.StopOptions{}); err != nil {
		t.Fatal(err)
	}
	left, err := c.ContainerInspect(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	alreadyStopped, err := stopObserved(ctx, c, TransportLocalProxy, created.ID)
	if err != nil || !alreadyStopped {
		t.Fatalf("somebody else's stop came first: alreadyStopped=%v err=%v", alreadyStopped, err)
	}
	found, err := c.ContainerInspect(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if found.State.Running || found.State.StartedAt != left.State.StartedAt || found.State.FinishedAt != left.State.FinishedAt {
		t.Errorf("the stopped container was touched: left %+v, found %+v", left.State, found.State)
	}

	if err := c.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	alreadyStopped, err = stopObserved(ctx, c, TransportLocalProxy, created.ID)
	if err != nil || alreadyStopped {
		t.Fatalf("a running container is stopped by this request: alreadyStopped=%v err=%v", alreadyStopped, err)
	}
	stopped, err := c.ContainerInspect(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stopped.State.Running {
		t.Error("the container is still running")
	}
}
