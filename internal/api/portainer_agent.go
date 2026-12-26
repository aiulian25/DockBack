package api

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// Keep the agent link inside the node's encrypted SSH record so it is rotated,
// backed up and removed along with the SSH credentials.
func (s *Server) linkedSecret(ctx context.Context, req addNodeReq, existing *store.Node, secret []byte) ([]byte, error) {
	if req.Transport == dockercli.TransportPortainer {
		return s.nativeSecret(ctx, req, existing)
	}
	if req.Transport != dockercli.TransportSSH {
		return secret, nil
	}
	var old *dockercli.AgentLink
	if existing != nil && existing.Transport == dockercli.TransportSSH {
		old = dockercli.ParseSSHCreds(OpenNodeSecret(existing.SecretEnc, s.cfg.EncryptionKey)).Agent
	}
	manager := ""
	if req.Manager != nil {
		manager = *req.Manager
	} else if old != nil {
		manager = old.Manager
	}
	if manager == "" {
		return secret, nil
	}
	if existing != nil && manager == existing.ID {
		return nil, errors.New("choose This server for its own Portainer")
	}
	if !s.portainerEnabled(manager) {
		return nil, errors.New("Portainer manager must be a local or SSH server with integration enabled")
	}
	link := old
	token := strings.TrimSpace(req.AgentToken)
	if token == "" && (old == nil || old.Manager != manager || existing.Address != req.Address) {
		return nil, errors.New("enter an access token for the selected Portainer manager")
	}
	if len(token) > 1024 || strings.ContainsAny(token, "\r\n") {
		return nil, errors.New("invalid manager access token")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	id := "probe-" + randToken()[:12]
	s.reg.Set(dockercli.NodeConn{ID: id, Address: req.Address, Transport: req.Transport, Secret: secret})
	defer s.reg.Remove(id)
	cli, err := s.reg.Get(id)
	if err != nil {
		return nil, err
	}
	if token != "" {
		link, err = s.engine.BindAgent(ctx, manager, token, cli)
		if err != nil {
			return nil, err
		}
	} else if err = s.engine.CheckAgent(ctx, link, cli); err != nil {
		return nil, err
	}
	var record map[string]any
	if json.Unmarshal(secret, &record) != nil || record == nil {
		return nil, errors.New("enter SSH credentials for the agent host")
	}
	record["agent"] = link
	return json.Marshal(record)
}

// SealNodeSecret supports legacy plaintext nodes. Never use that fallback for an agent token.
func agentSealed(transport string, plain, sealed []byte) bool {
	if transport == dockercli.TransportPortainer {
		return isSealedNodeSecret(sealed)
	}
	return transport != dockercli.TransportSSH || isSealedNodeSecret(sealed) || dockercli.ParseSSHCreds(plain).Agent == nil
}
