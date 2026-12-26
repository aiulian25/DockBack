package dockercli

import (
	"context"
	"errors"
	"net"
)

// AgentLink is stored inside the existing sealed SSH credential. The manager
// holds the compose files. The SSH node owns the containers and their data.
type AgentLink struct {
	Manager                    string
	Endpoint                   int
	Engine, Certificate, Token string
}

func (r *Registry) PortainerNode(id string) (string, *AgentLink, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	spec, ok := r.specs[id]
	if !ok {
		return "", nil, false
	}
	if id == "local" || spec.Transport == TransportPortainer {
		return id, nil, true
	}
	if spec.Transport != TransportSSH {
		return "", nil, false
	}
	link := ParseSSHCreds(spec.Secret).Agent
	if link == nil {
		return id, nil, true
	}
	return link.Manager, link, true
}

// Restrict this extra channel to Portainer's loopback listener. Host and
// port never come from a browser, container label or archived definition.
func (r *Registry) DialPortainer(ctx context.Context, id string) (net.Conn, error) {
	if _, err := r.Get(id); err != nil {
		return nil, err
	}
	r.mu.Lock()
	tunnel := r.tunnels[id]
	r.mu.Unlock()
	if tunnel == nil {
		return nil, errors.New("Portainer manager requires SSH")
	}
	conn, err := tunnel.sshClient(ctx)
	if err != nil {
		return nil, err
	}
	return conn.DialContext(ctx, "tcp", "127.0.0.1:9443")
}
