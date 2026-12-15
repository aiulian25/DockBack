package dockercli

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/client"
)

const (
	stopDaemonAPIVersion = "1.44"
	stopTestNode         = "n1"
	stopTestStopPath     = "/v" + stopDaemonAPIVersion + "/containers/app/stop"
)

// stopDaemon answers a stop the way a Docker daemon does: it stops a container that
// is running, has nothing to do for one that is not, and does not know the rest.
type stopDaemon struct {
	running map[string]bool
	stops   []string
}

func (daemon *stopDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("API-Version", stopDaemonAPIVersion)
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		return
	}
	daemon.stops = append(daemon.stops, r.URL.Path)
	id := path.Base(path.Dir(r.URL.Path))
	running, known := daemon.running[id]
	if !known {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No such container: ` + id + `"}`))
		return
	}
	if !running {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	daemon.running[id] = false
	w.WriteHeader(http.StatusNoContent)
}

func overPlainTCP(t *testing.T, daemon *stopDaemon) NodeConn {
	t.Helper()
	server := httptest.NewServer(daemon)
	t.Cleanup(server.Close)
	return NodeConn{ID: stopTestNode, Transport: TransportTCPProxy, Address: "tcp://" + server.Listener.Addr().String()}
}

// overMutualTLS is a daemon that turns away a client without the certificate, so a
// stop that arrives got there over the node's own TLS connection.
func overMutualTLS(t *testing.T, daemon *stopDaemon) NodeConn {
	t.Helper()
	server, bundle := mutualTLSDaemon(t, daemon)
	server.StartTLS()
	t.Cleanup(server.Close)
	return NodeConn{ID: stopTestNode, Transport: TransportMTLS, Address: "tcp://" + server.Listener.Addr().String(), Secret: bundle}
}

// mutualTLSDaemon is a server, not yet started, that lets in only a client with the
// certificate, and the bundle a node needs to be that client.
func mutualTLSDaemon(t *testing.T, daemon http.Handler) (*httptest.Server, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "dockback stop test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	trusted := x509.NewCertPool()
	trusted.AppendCertsFromPEM(certPEM)
	server := httptest.NewUnstartedServer(daemon)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: trusted}
	bundle := strings.Join([]string{string(certPEM), string(certPEM), string(keyPEM)}, "\n---\n")
	return server, []byte(bundle)
}

func stopRegistry(t *testing.T, node NodeConn) *Registry {
	t.Helper()
	registry := NewRegistry()
	registry.Set(node)
	t.Cleanup(func() { registry.Remove(node.ID) })
	return registry
}

// DBC-010. The one fact the Docker client drops: whether the daemon stopped the
// container for this request, or found it stopped already.
func TestAStopSaysWhetherThereWasAnythingToStop(t *testing.T) {
	transports := map[string]func(*testing.T, *stopDaemon) NodeConn{"tcp proxy": overPlainTCP, "mutual TLS": overMutualTLS}
	for name, reach := range transports {
		t.Run(name, func(t *testing.T) {
			daemon := &stopDaemon{running: map[string]bool{"app": true}}
			registry := stopRegistry(t, reach(t, daemon))

			alreadyStopped, err := registry.StopContainer(context.Background(), stopTestNode, "app")
			if err != nil || alreadyStopped {
				t.Fatalf("a running container is stopped by this request: alreadyStopped=%v err=%v", alreadyStopped, err)
			}
			alreadyStopped, err = registry.StopContainer(context.Background(), stopTestNode, "app")
			if err != nil || !alreadyStopped {
				t.Fatalf("a stopped container had nothing to stop: alreadyStopped=%v err=%v", alreadyStopped, err)
			}

			if !slices.Equal(daemon.stops, []string{stopTestStopPath, stopTestStopPath}) {
				t.Errorf("the daemon was asked %v, want the Docker client's own request twice, at the version the daemon speaks", daemon.stops)
			}
		})
	}
}

// What the daemon refuses comes back as the Docker client reports it, so callers
// that tell one failure from another still can.
func TestAStopThatFailsFailsAsTheDockerClientDoes(t *testing.T) {
	registry := stopRegistry(t, overPlainTCP(t, &stopDaemon{running: map[string]bool{}}))

	alreadyStopped, err := registry.StopContainer(context.Background(), stopTestNode, "gone")

	if alreadyStopped || !client.IsErrNotFound(err) || !strings.Contains(err.Error(), "No such container: gone") {
		t.Errorf("alreadyStopped=%v err=%v", alreadyStopped, err)
	}
}

func TestAStopOnAnUnknownNodeIsAnError(t *testing.T) {
	if _, err := NewRegistry().StopContainer(context.Background(), "nowhere", "app"); err == nil {
		t.Error("a node that is not registered cannot be asked to stop anything")
	}
}

// The pooled client is every other request's too, exec streams included, and those
// find their dialer on the transport it was built with.
func TestObservingAStopLeavesThePooledClientAsItWas(t *testing.T) {
	registry := stopRegistry(t, overPlainTCP(t, &stopDaemon{running: map[string]bool{"app": true}}))
	pooled, err := registry.Get(stopTestNode)
	if err != nil {
		t.Fatal(err)
	}
	before := pooled.HTTPClient().Transport

	if _, err := registry.StopContainer(context.Background(), stopTestNode, "app"); err != nil {
		t.Fatal(err)
	}

	if after := pooled.HTTPClient().Transport; after != before {
		t.Errorf("the pooled client's transport changed from %T to %T", before, after)
	}
	if again, err := registry.Get(stopTestNode); err != nil || again != pooled {
		t.Errorf("the registry no longer holds the same client: %v", err)
	}
}
