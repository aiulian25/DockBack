package dockercli

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
)

// The failure matrix's mutual TLS row: a host added over mutual TLS answered,
// listed its containers and created one, and then every volume backup and
// restore failed at "sidecar attach: unexpected EOF". The node's transport
// offered HTTP/2, the daemon took it, and the Docker client dials its attach
// and exec streams with the same TLS settings and speaks HTTP/1.1 on them.

const (
	attachDaemonAPIVersion = "1.44"
	attachUpgradeAnswer    = "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n"
	attachPathSuffix       = "/attach"
	execStartPathSuffix    = "/start"
	execCreatePathSuffix   = "/exec"
	execCreateAnswer       = `{"Id":"exec-1"}`
)

// attachDaemon answers as a Docker daemon behind TLS does. It speaks HTTP/2 with
// a client that offers it, and it turns an attach into a raw stream, which only
// a connection that is not HTTP/2 can become. The stream echoes what it is sent.
type attachDaemon struct {
	guard     sync.Mutex
	protocols []string
}

func (daemon *attachDaemon) record(request *http.Request) {
	daemon.guard.Lock()
	defer daemon.guard.Unlock()
	daemon.protocols = append(daemon.protocols, request.URL.Path+" over "+request.Proto)
}

func (daemon *attachDaemon) served() []string {
	daemon.guard.Lock()
	defer daemon.guard.Unlock()
	return append([]string(nil), daemon.protocols...)
}

func (daemon *attachDaemon) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	daemon.record(request)
	response.Header().Set("API-Version", attachDaemonAPIVersion)
	if strings.HasSuffix(request.URL.Path, execCreatePathSuffix) {
		response.Header().Set("Content-Type", "application/json")
		response.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(response, execCreateAnswer)
		return
	}
	opensStream := strings.HasSuffix(request.URL.Path, attachPathSuffix) || strings.HasSuffix(request.URL.Path, execStartPathSuffix)
	if !opensStream {
		return
	}
	// An exec start carries its options as a body, which is not part of the stream.
	_, _ = io.Copy(io.Discard, request.Body)
	hijacker, canBecomeAStream := response.(http.Hijacker)
	if !canBecomeAStream {
		response.WriteHeader(http.StatusInternalServerError)
		return
	}
	connection, stream, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer connection.Close()
	_, _ = stream.WriteString(attachUpgradeAnswer)
	_ = stream.Flush()
	_, _ = io.Copy(connection, stream)
}

func startAttachDaemon(t *testing.T) (*attachDaemon, NodeConn) {
	t.Helper()
	daemon := &attachDaemon{}
	server, bundle := mutualTLSDaemon(t, daemon)
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	return daemon, NodeConn{ID: stopTestNode, Transport: TransportMTLS, Address: "tcp://" + server.Listener.Addr().String(), Secret: bundle}
}

// echoed sends text down an attached stream, ends its side, and returns what
// came back.
func echoed(t *testing.T, stream types.HijackedResponse, text string) string {
	t.Helper()
	if _, err := io.WriteString(stream.Conn, text); err != nil {
		t.Fatalf("writing to the stream: %v", err)
	}
	if err := stream.CloseWrite(); err != nil {
		t.Fatalf("ending the stream: %v", err)
	}
	received, err := io.ReadAll(stream.Reader)
	if err != nil {
		t.Fatalf("reading the stream: %v", err)
	}
	return string(received)
}

func TestANodeOverMutualTLSCanAttachAndExec(t *testing.T) {
	daemon, node := startAttachDaemon(t)
	registry := stopRegistry(t, node)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pooled, err := registry.Get(node.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Something is asked of the daemon first, as it always has been by the time a
	// backup attaches: a transport settles which protocols it offers on first use.
	if _, err := pooled.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}

	attached, err := pooled.ContainerAttach(ctx, "sidecar", container.AttachOptions{Stream: true, Stdin: true, Stdout: true, Stderr: true})
	if err != nil {
		t.Fatalf("attach over mutual TLS: %v (the daemon served %q)", err, daemon.served())
	}
	defer attached.Close()
	const archive = "the bytes of a volume archive"
	if got := echoed(t, attached, archive); got != archive {
		t.Errorf("the attached stream returned %q, want %q", got, archive)
	}

	created, err := pooled.ContainerExecCreate(ctx, "sidecar", container.ExecOptions{Cmd: []string{"true"}, AttachStdin: true, AttachStdout: true})
	if err != nil {
		t.Fatalf("exec create over mutual TLS: %v", err)
	}
	execAttached, err := pooled.ContainerExecAttach(ctx, created.ID, container.ExecStartOptions{})
	if err != nil {
		t.Fatalf("exec attach over mutual TLS: %v (the daemon served %q)", err, daemon.served())
	}
	defer execAttached.Close()
	const command = "what a command is sent"
	if got := echoed(t, execAttached, command); got != command {
		t.Errorf("the exec stream returned %q, want %q", got, command)
	}
}
