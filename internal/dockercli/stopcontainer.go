package dockercli

import (
	"context"
	"net/http"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
)

// mutualTLSScheme is the URL scheme of a daemon reached over mutual TLS.
const mutualTLSScheme = "https"

// stopAnswer keeps the status of the last answer a daemon gave through it.
type stopAnswer struct {
	connections http.RoundTripper
	status      int
}

func (answer *stopAnswer) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := answer.connections.RoundTrip(request)
	if err == nil {
		answer.status = response.StatusCode
	}
	return response, err
}

// StopContainer asks a node's daemon to stop a container and says whether there was
// anything to stop. A daemon answers a stop of a container that is not running with
// "not modified", and the Docker client reports that as the same success as a stop
// that happened. A caller that starts the container again afterwards has to know the
// difference: a container somebody else stopped first is not its to start (DBC-010).
func (r *Registry) StopContainer(ctx context.Context, nodeID, containerID string) (alreadyStopped bool, err error) {
	pooled, err := r.Get(nodeID)
	if err != nil {
		return false, err
	}
	return stopObserved(ctx, pooled, r.TransportFor(nodeID), containerID)
}

// stopObserved sends the stop through a client made for it, which keeps the daemon's
// answer. The pooled client cannot be made to: it finds the dialer for its exec
// streams on a transport it built itself, so that transport is left alone. The
// client made here sends its request over the pooled client's connections, which is
// what makes it work on every node transport, and settles the API version with the
// daemon for itself, as the pooled client does.
func stopObserved(ctx context.Context, pooled *client.Client, transport, containerID string) (alreadyStopped bool, err error) {
	observed := pooled.HTTPClient()
	answer := &stopAnswer{connections: observed.Transport}
	observed.Transport = answer
	options := []client.Opt{
		client.WithHost(pooled.DaemonHost()),
		client.WithHTTPClient(observed),
		client.WithAPIVersionNegotiation(),
	}
	if transport == TransportMTLS {
		options = append(options, client.WithScheme(mutualTLSScheme))
	}
	observer, err := client.NewClientWithOpts(options...)
	if err != nil {
		return false, err
	}
	if err := observer.ContainerStop(ctx, containerID, container.StopOptions{}); err != nil {
		return false, err
	}
	return answer.status == http.StatusNotModified, nil
}
