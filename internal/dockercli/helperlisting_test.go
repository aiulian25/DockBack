package dockercli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/docker/docker/client"
)

const (
	operatorsContainer    = "app"
	helperAsDockerNamesIt = "nice_hellman"
	folderBothAreListedOn = "/srv/shared"
	apiVersionOfTheDaemon = "1.44"
)

// listedOnTheFolder is one container as the daemon lists it: with the folder
// among its mounts, whether it mounts the folder itself or borrows the mount.
func listedOnTheFolder(name string, labels map[string]string) map[string]any {
	return map[string]any{
		"Id":     "id-" + name,
		"Names":  []string{"/" + name},
		"Labels": labels,
		"Mounts": []map[string]any{{"Type": "bind", "Source": folderBothAreListedOn, "Destination": "/data"}},
	}
}

// daemonThatLists answers every request with this list of containers.
func daemonThatLists(t *testing.T, listed ...map[string]any) *client.Client {
	t.Helper()
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", apiVersionOfTheDaemon)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(listed)
	}))
	t.Cleanup(daemon.Close)
	daemonClient, err := client.NewClientWithOpts(client.WithHost("tcp://"+daemon.Listener.Addr().String()), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { daemonClient.Close() })
	return daemonClient
}

func listedByName(t *testing.T, containers []*Container, name string) *Container {
	t.Helper()
	for _, listed := range containers {
		if listed.Name == name {
			return listed
		}
	}
	t.Fatalf("%s is not in the list", name)
	return nil
}

// The failure matrix's shared-writers row failed once because a helper that
// measures a mount's size was alive while the node's containers were listed.
// Docker lists the mounts a helper borrows as the helper's own, so the label
// DockBack stamps on its helpers is the only thing that tells the two apart.
func TestAListedHelperIsMarkedAsOne(t *testing.T) {
	daemonClient := daemonThatLists(t,
		listedOnTheFolder(operatorsContainer, map[string]string{"com.example.role": "app"}),
		listedOnTheFolder(helperAsDockerNamesIt, sidecarLabels()),
	)

	containers, err := ListContainers(context.Background(), daemonClient)
	if err != nil {
		t.Fatal(err)
	}

	if !listedByName(t, containers, helperAsDockerNamesIt).Helper {
		t.Error("a container with the label DockBack stamps on its helpers is not marked as a helper")
	}
	if listedByName(t, containers, operatorsContainer).Helper {
		t.Error("a container of the operator's is marked as a helper")
	}
}

// The inventory is cached as JSON, and labels are left out of it.
func TestAHelperIsStillMarkedAfterTheListIsSavedAndReadBack(t *testing.T) {
	daemonClient := daemonThatLists(t, listedOnTheFolder(helperAsDockerNamesIt, sidecarLabels()))
	containers, err := ListContainers(context.Background(), daemonClient)
	if err != nil {
		t.Fatal(err)
	}

	saved, err := json.Marshal(containers)
	if err != nil {
		t.Fatal(err)
	}
	var readBack []*Container
	if err := json.Unmarshal(saved, &readBack); err != nil {
		t.Fatal(err)
	}

	helper := listedByName(t, readBack, helperAsDockerNamesIt)
	if len(helper.Labels) != 0 {
		t.Fatalf("fixture: labels are expected to be left out of the saved list, and it holds %v", helper.Labels)
	}
	if !helper.Helper {
		t.Error("a helper read back from the saved list is no longer marked as one")
	}
}
