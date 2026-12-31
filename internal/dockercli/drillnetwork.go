package dockercli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
)

// A drill of an application that needs other services boots them beside it, on
// a network of the drill's own. The network is internal, so Docker gives it no
// route out, and its gateway is isolated, so the machine itself has no address
// on it: the throwaway containers reach each other and nothing else, neither
// the real stack, nor the internet, nor a service listening on the machine.
// Without the isolated gateway a container on an internal network still
// reaches every service the machine listens for on all its addresses.

const (
	drillNetworkNamePrefix = drillNamePrefix + "net-"
	drillNetworkDriver     = "bridge"
	// Docker Engine 28 and later. An older one refuses the network, and the
	// drill then boots its container alone.
	bridgeGatewayModeOption = "com.docker.network.bridge.gateway_mode_ipv4"
	gatewayModeIsolated     = "isolated"
	drillNoNetwork          = "none"
	// How long a companion without a healthcheck has to stay up before the
	// application that needs it is started.
	companionSettleTime = 5 * time.Second
)

// DrillNetwork is the private network of one drill.
type DrillNetwork struct {
	ID     string
	name   string
	client *client.Client
	over   func()
}

// CreateDrillNetwork makes the network a drill's containers share. The caller
// removes it once every container on it is gone.
func CreateDrillNetwork(ctx context.Context, c *client.Client) (*DrillNetwork, error) {
	name := drillNetworkNamePrefix + randHex(drillNameRandomBytes)
	drillsUnderWay.Store(name, struct{}{})
	over := func() { drillsUnderWay.Delete(name) }
	withoutIPv6 := false
	created, err := c.NetworkCreate(ctx, name, network.CreateOptions{
		Driver: drillNetworkDriver, Internal: true, EnableIPv6: &withoutIPv6, Labels: sidecarLabels(),
		Options: map[string]string{bridgeGatewayModeOption: gatewayModeIsolated},
	})
	if err != nil {
		over()
		return nil, fmt.Errorf("this Docker Engine did not make a network closed to the machine itself (it takes Engine 28 or later): %w", err)
	}
	return &DrillNetwork{ID: created.ID, name: name, client: c, over: over}, nil
}

// Remove removes the network. One that could not be removed is a leftover from
// then on, and goes with the next sweep of its node (RemoveDrillLeftovers).
func (drillNetwork *DrillNetwork) Remove() {
	ctx, cancel := context.WithTimeout(context.Background(), drillRemovalTimeout)
	defer cancel()
	_ = drillNetwork.client.NetworkRemove(ctx, drillNetwork.ID)
	drillNetwork.over()
}

// Seat places a container on the network under the names the others look it
// up by.
func (drillNetwork *DrillNetwork) Seat(aliases []string) *DrillSeat {
	return &DrillSeat{networkName: drillNetwork.name, aliases: aliases}
}

// DrillSeat is one container's place on a drill's network.
type DrillSeat struct {
	networkName string
	aliases     []string
}

func (seat *DrillSeat) networkMode() container.NetworkMode {
	if seat == nil {
		return drillNoNetwork
	}
	return container.NetworkMode(seat.networkName)
}

func (seat *DrillSeat) endpoints() *network.NetworkingConfig {
	if seat == nil {
		return nil
	}
	return &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
		seat.networkName: {Aliases: seat.aliases},
	}}
}

// WaitDrillCompanion waits until a service booted for another container's drill
// can be relied on: healthy when it has a healthcheck, and otherwise still
// running after a short while. One that exits is an error, with its last words.
func WaitDrillCompanion(ctx context.Context, c *client.Client, id string) error {
	_, err := waitBootProof(ctx, c, id, func(healthStatus string, waited time.Duration) bool {
		return healthStatus == "" && waited >= companionSettleTime
	})
	return err
}

// removeDrillNetworkLeftovers removes the drill networks on a node that no
// drill of this process is using. A network that still has a container on it
// is refused by the daemon and stays for the sweep after that container's.
func removeDrillNetworkLeftovers(ctx context.Context, c *client.Client) {
	marked := filters.NewArgs(filters.Arg("label", sidecarLabelKey+"=1"))
	listed, err := c.NetworkList(ctx, network.ListOptions{Filters: marked})
	if err != nil {
		return
	}
	for _, found := range listed {
		if !strings.HasPrefix(found.Name, drillNetworkNamePrefix) || drillIsUnderWay(found.Name) {
			continue
		}
		_ = c.NetworkRemove(ctx, found.ID)
	}
}

// RecordedNetworkNames is every name a recorded container answered to on its
// networks: its hostname and the aliases of each network it was on.
func RecordedNetworkNames(inspectJSON []byte) []string {
	var recorded types.ContainerJSON
	if err := json.Unmarshal(inspectJSON, &recorded); err != nil {
		return nil
	}
	var names []string
	if recorded.Config != nil && recorded.Config.Hostname != "" {
		names = append(names, recorded.Config.Hostname)
	}
	if recorded.NetworkSettings == nil {
		return names
	}
	for _, endpoint := range recorded.NetworkSettings.Networks {
		if endpoint != nil {
			names = append(names, endpoint.Aliases...)
		}
	}
	return names
}
