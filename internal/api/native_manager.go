package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// A certificate probe never sends credentials. Require a second explicit
// request with the fingerprint the user verified before discovery or saving.
func (s *Server) handleManagerDiscovery(w http.ResponseWriter, r *http.Request) {
	var req addNodeReq
	if readJSON(r, &req) != nil || req.Transport != dockercli.TransportPortainer {
		errJSON(w, 400, "Invalid Portainer request")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if req.Pin == "" {
		pin, err := dockercli.ManagerFingerprint(ctx, req.Address)
		if err != nil {
			errJSON(w, 400, err.Error())
			return
		}
		previous, err := s.managerTrust(req.Address)
		if err != nil {
			errJSON(w, 500, "Could not read Portainer certificate trust")
			return
		}
		writeJSON(w, 200, map[string]any{"fingerprint": pin, "trusted": previous == pin, "changed": previous != "" && previous != pin})
		return
	}
	var old *store.Node
	if req.ID != "" {
		old, _ = s.store.GetNode(req.ID)
	}
	cred, err := s.nativeCredentials(req, old)
	if err != nil {
		errJSON(w, 400, err.Error())
		return
	}
	m, err := dockercli.NewManager(req.Address, cred)
	if err != nil {
		errJSON(w, 400, err.Error())
		return
	}
	defer m.Close()
	envs, err := m.Environments(ctx)
	if err != nil {
		errJSON(w, 400, err.Error())
		return
	}
	// A manager running on the DockBack host often lists the same engine
	// as the built-in proxy. Keep it out of Select all, even if it was renamed.
	var localIDs []int
	if local := s.localProxyEngine(ctx); local != "" {
		probes, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		for _, env := range envs {
			if env.Type == 1 && env.Status != 2 {
				if id, err := m.VerifyEnvironment(probes, env.ID); err == nil && id == local {
					localIDs = append(localIDs, env.ID)
				}
			}
		}
	}
	writeJSON(w, 200, map[string]any{"environments": envs, "local_endpoints": localIDs})
}

// Trust is scoped to one HTTPS origin and survives a cancelled add dialog.
// Existing installations already have verified pins in encrypted node records.
// An explicit replacement always takes precedence over those older records.
func (s *Server) managerTrust(address string) (string, error) {
	origin := managerOrigin(address)
	pin, err := s.store.GetSetting("portainer.trust."+origin, "")
	if err != nil || pin != "" {
		return pin, err
	}
	nodes, err := s.store.ListNodes()
	if err != nil {
		return "", err
	}
	for _, n := range nodes {
		if n.Transport != dockercli.TransportPortainer || managerOrigin(n.Address) != origin {
			continue
		}
		var cred dockercli.PortainerCredentials
		if json.Unmarshal(OpenNodeSecret(n.SecretEnc, s.cfg.EncryptionKey), &cred) != nil || cred.Pin == "" {
			continue
		}
		if pin != "" && pin != cred.Pin {
			return "", nil
		} // conflicting old pins require confirmation
		pin = cred.Pin
	}
	return pin, nil
}

// Acknowledging the certificate never releases or rebinds saved credentials.
// Re-probe before recording it so a change since the prompt cannot be accepted.
func (s *Server) handleTrustManager(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Address string `json:"address"`
		Pin     string `json:"portainer_pin"`
	}
	if readJSON(r, &req) != nil || len(req.Pin) != 64 {
		errJSON(w, 400, "Verify the Portainer certificate first")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	pin, err := dockercli.ManagerFingerprint(ctx, req.Address)
	if err != nil {
		errJSON(w, 400, err.Error())
		return
	}
	if pin != req.Pin {
		errJSON(w, 409, "Portainer certificate changed. Check the new fingerprint before trusting it.")
		return
	}
	origin := managerOrigin(req.Address)
	if err := s.store.SetSetting("portainer.trust."+origin, pin); err != nil {
		errJSON(w, 500, "Could not save Portainer certificate trust")
		return
	}
	_ = s.store.Audit(userFrom(r), "portainer.trust", origin, pin)
	writeJSON(w, 200, map[string]bool{"trusted": true})
}

func (s *Server) nativeCredentials(req addNodeReq, old *store.Node) (dockercli.PortainerCredentials, error) {
	cred := dockercli.PortainerCredentials{Pin: req.Pin, Endpoint: req.Endpoint}
	if req.Secret != "" {
		switch req.AuthMethod {
		case "login":
			cred.User = strings.TrimSpace(req.Username)
			cred.Password = req.Secret
		case "token":
			cred.Token = strings.TrimSpace(req.Secret)
		default:
			return cred, errors.New("select Portainer login or token")
		}
	} else {
		if old == nil || old.Transport != dockercli.TransportPortainer || old.Address != req.Address || json.Unmarshal(OpenNodeSecret(old.SecretEnc, s.cfg.EncryptionKey), &cred) != nil || cred.Pin != req.Pin {
			return cred, errors.New("enter credentials for this Portainer server and certificate")
		}
		if req.Username != "" || (req.AuthMethod == "login") != (cred.User != "") {
			return cred, errors.New("enter a new credential when changing the Portainer login method or username")
		}
		cred.Endpoint = req.Endpoint
	}
	return cred, nil
}

func (s *Server) nativeSecret(ctx context.Context, req addNodeReq, old *store.Node) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cred, err := s.nativeCredentials(req, old)
	if err != nil {
		return nil, err
	}
	if old != nil && old.Transport == dockercli.TransportPortainer {
		var prior dockercli.PortainerCredentials
		if json.Unmarshal(OpenNodeSecret(old.SecretEnc, s.cfg.EncryptionKey), &prior) != nil || prior.Endpoint != req.Endpoint || old.Address != req.Address {
			return nil, errors.New("add a new node for another Portainer environment to keep backup histories separate")
		}
		cred.Engine = prior.Engine
	}
	m, err := dockercli.NewManager(req.Address, cred)
	if err != nil {
		return nil, err
	}
	defer m.Close()
	envs, err := m.Environments(ctx)
	if err != nil {
		return nil, err
	}
	for _, ep := range envs {
		if ep.ID != req.Endpoint {
			continue
		}
		if ep.Status == 2 {
			return nil, errors.New("Portainer reports that this environment is offline")
		}
		cred.Engine, err = m.Verify(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(cred)
	}
	return nil, errors.New("choose an accessible Docker Standalone environment")
}

func (s *Server) handlePortainerGitSources(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"portainer_token"`
	}
	id := r.PathValue("id")
	if readJSON(r, &req) != nil || !s.portainerEnabled(id) || len(req.Token) > 1024 || strings.ContainsAny(req.Token, "\r\n") {
		errJSON(w, 400, "Invalid Portainer source request")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	sources, err := s.engine.PortainerGitSources(ctx, id, strings.TrimSpace(req.Token))
	if err != nil {
		errJSON(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, sources)
}
