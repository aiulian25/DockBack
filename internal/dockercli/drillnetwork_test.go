package dockercli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
)

const (
	networksCreatePath   = "/networks/create"
	networkTooOldMessage = `{"message":"unknown gateway mode"}`
)

func clientOf(t *testing.T, daemon *httptest.Server) *client.Client {
	t.Helper()
	daemonClient, err := client.NewClientWithOpts(client.WithHost("tcp://"+daemon.Listener.Addr().String()), client.WithVersion("1.44"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { daemonClient.Close() })
	return daemonClient
}

// The network a drill's containers share must lead nowhere: not out, and not
// to the machine it is on.
func TestADrillsNetworkIsClosedToTheOutsideAndToTheMachine(t *testing.T) {
	var asked network.CreateRequest
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, networksCreatePath) {
			_ = json.NewDecoder(r.Body).Decode(&asked)
			_, _ = w.Write([]byte(`{"Id":"the-drills-network"}`))
		}
	}))
	defer daemon.Close()

	drillNetwork, err := CreateDrillNetwork(context.Background(), clientOf(t, daemon))
	if err != nil {
		t.Fatal(err)
	}
	defer drillNetwork.Remove()

	if !asked.Internal {
		t.Error("the network was not asked for as internal")
	}
	if asked.Options[bridgeGatewayModeOption] != gatewayModeIsolated {
		t.Errorf("the gateway mode asked for is %q, want isolated", asked.Options[bridgeGatewayModeOption])
	}
	if asked.EnableIPv6 == nil || *asked.EnableIPv6 {
		t.Error("IPv6, which the isolated gateway does not cover, was not switched off")
	}
	if !carriesSidecarLabel(asked.Labels) || !strings.HasPrefix(asked.Name, drillNetworkNamePrefix) {
		t.Errorf("a sweep would not know the network %q with labels %v as a drill's", asked.Name, asked.Labels)
	}
	if !drillIsUnderWay(asked.Name) {
		t.Error("the network is not held as under way, so a sweep could take it from the drill")
	}
}

// A Docker Engine that cannot close the network to the machine gets no
// network at all: the drill then boots its container alone.
func TestNoNetworkIsMadeOnAnEngineThatCannotCloseItToTheMachine(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(networkTooOldMessage))
	}))
	defer daemon.Close()

	if _, err := CreateDrillNetwork(context.Background(), clientOf(t, daemon)); err == nil {
		t.Fatal("a network was reported made although the daemon refused it")
	}
}

func TestTheSweepRemovesADrillsNetworkThatNoDrillIsUsing(t *testing.T) {
	underWay := drillNetworkNamePrefix + "0123456789ab"
	drillsUnderWay.Store(underWay, struct{}{})
	defer drillsUnderWay.Delete(underWay)
	listed := `[{"Id":"left","Name":"` + drillNetworkNamePrefix + `aaaaaaaaaaaa"},{"Id":"in-use","Name":"` + underWay + `"},{"Id":"operators","Name":"operators-own"}]`
	var removed []string
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			removed = append(removed, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			return
		}
		_, _ = w.Write([]byte(listed))
	}))
	defer daemon.Close()

	removeDrillNetworkLeftovers(context.Background(), clientOf(t, daemon))

	if len(removed) != 1 || removed[0] != "left" {
		t.Errorf("removed %v, want only the network no drill is using", removed)
	}
}
