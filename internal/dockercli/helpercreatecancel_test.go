package dockercli

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
)

const helperMadeAfterTheCallerLeft = "made-after-the-caller-left"

// A daemon that has begun a create finishes it whether or not the caller is
// still there. The helper it makes for a caller that has gone must be removed.
func TestAHelperWhoseCreateOutlivesItsCallerIsRemoved(t *testing.T) {
	ctx, callerLeaves := context.WithCancel(context.Background())
	defer callerLeaves()
	removed := make(chan string, 1)
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create") {
			callerLeaves()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"` + helperMadeAfterTheCallerLeft + `"}`))
			return
		}
		if r.Method == http.MethodDelete {
			removed <- r.URL.Path
		}
	}))
	defer daemon.Close()
	daemonClient, err := client.NewClientWithOpts(client.WithHost("tcp://"+daemon.Listener.Addr().String()), client.WithVersion("1.44"))
	if err != nil {
		t.Fatal(err)
	}
	defer daemonClient.Close()

	_, err = createHelper(ctx, daemonClient, &container.Config{Labels: sidecarLabels()}, &container.HostConfig{})

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want the caller's cancellation, got %v", err)
	}
	select {
	case path := <-removed:
		if !strings.HasSuffix(path, "/containers/"+helperMadeAfterTheCallerLeft) {
			t.Fatalf("removed %s, not the helper that was made", path)
		}
	default:
		t.Fatal("the helper the daemon made was left on the node")
	}
}

func TestNoHelperIsCreatedForACallerThatHasAlreadyLeft(t *testing.T) {
	ctx, callerLeaves := context.WithCancel(context.Background())
	callerLeaves()
	daemon := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the daemon was asked for a helper nobody is waiting for")
	}))
	defer daemon.Close()
	daemonClient, err := client.NewClientWithOpts(client.WithHost("tcp://"+daemon.Listener.Addr().String()), client.WithVersion("1.44"))
	if err != nil {
		t.Fatal(err)
	}
	defer daemonClient.Close()

	if _, err := createHelper(ctx, daemonClient, &container.Config{}, &container.HostConfig{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("want the caller's cancellation, got %v", err)
	}
}
