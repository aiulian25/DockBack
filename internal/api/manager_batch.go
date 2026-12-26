package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

var (
	errDuplicateEnvironment = errors.New("this Portainer environment or Docker engine is already connected")
	errDuplicateNodeName    = errors.New("choose a different node name, that name is already in use")
)

func managerOrigin(address string) string {
	return strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(address), "/"), ":443")
}

// Recheck under a lock so two browsers or a retry after a lost response cannot
// register the same engine twice. Endpoint numbers are local to each manager.
func (s *Server) saveNode(n *store.Node, secret []byte) error {
	if n.Transport != dockercli.TransportPortainer {
		return s.store.UpsertNode(n)
	}
	var cred dockercli.PortainerCredentials
	if json.Unmarshal(secret, &cred) != nil || cred.Engine == "" {
		return errors.New("missing verified Docker engine")
	}
	s.enrollmentMu.Lock()
	defer s.enrollmentMu.Unlock()
	nodes, err := s.store.ListNodes()
	if err != nil {
		return err
	}
	nameTaken := false
	for _, old := range nodes {
		if old.ID == n.ID {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(old.Name), strings.TrimSpace(n.Name)) {
			nameTaken = true
		}
		if old.Transport != dockercli.TransportPortainer {
			continue
		}
		var saved dockercli.PortainerCredentials
		if json.Unmarshal(OpenNodeSecret(old.SecretEnc, s.cfg.EncryptionKey), &saved) != nil {
			continue
		}
		if cred.Engine == saved.Engine || (managerOrigin(old.Address) == managerOrigin(n.Address) && saved.Endpoint == cred.Endpoint) {
			return errDuplicateEnvironment
		}
	}
	if nameTaken {
		return errDuplicateNodeName
	}
	return s.store.UpsertNode(n)
}

// An unavailable local proxy must not prevent enrollment of remote hosts.
func (s *Server) localProxyEngine(ctx context.Context) string {
	n, err := s.store.GetNode("local")
	if err != nil || n.Transport != dockercli.TransportLocalProxy {
		return ""
	}
	cli, err := s.reg.Get(n.ID)
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	info, err := cli.Info(ctx)
	if err != nil {
		return ""
	}
	return info.ID
}

type managerItem struct {
	Endpoint int    `json:"endpoint"`
	Name     string `json:"name"`
}
type managerBatch struct {
	addNodeReq
	Action string        `json:"action"`
	Items  []managerItem `json:"items"`
}
type managerResult struct {
	Endpoint int    `json:"endpoint"`
	Error    string `json:"error,omitempty"`
	NodeID   string `json:"node_id,omitempty"`
}

func (s *Server) handleManagerBatch(w http.ResponseWriter, r *http.Request) {
	var req managerBatch
	if readJSON(r, &req) != nil {
		errJSON(w, 400, "invalid Portainer batch")
		return
	}
	results, err := s.runManagerBatch(r.Context(), req, userFrom(r))
	if err != nil {
		errJSON(w, 400, err.Error())
		return
	}
	added := false
	for _, result := range results {
		if result.NodeID != "" {
			go s.refreshNode(result.NodeID)
			added = true
		}
	}
	if added {
		go s.manageWatchers()
	}
	writeJSON(w, 200, results)
}

// Verify each selected engine against a fresh access list before persisting
// anything. A slow or offline agent should not block its healthy siblings.
func (s *Server) runManagerBatch(ctx context.Context, req managerBatch, user string) ([]managerResult, error) {
	if req.Transport != dockercli.TransportPortainer || req.ID != "" || req.Endpoint != 0 || (req.Action != "test" && req.Action != "add") || len(req.Items) == 0 {
		return nil, errors.New("choose Portainer environments to test or add")
	}
	seen := map[int]bool{}
	for _, item := range req.Items {
		if item.Endpoint <= 0 || seen[item.Endpoint] || (req.Action == "add" && strings.TrimSpace(item.Name) == "") {
			return nil, errors.New("provide distinct environment IDs and a name for each node")
		}
		seen[item.Endpoint] = true
	}
	cred, err := s.nativeCredentials(req.addNodeReq, nil)
	if err != nil {
		return nil, err
	}
	m, err := dockercli.NewManager(req.Address, cred)
	if err != nil {
		return nil, err
	}
	defer m.Close()
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	envs, err := m.Environments(ctx)
	if err != nil {
		return nil, err
	}
	accessible := map[int]dockercli.Environment{}
	for _, e := range envs {
		accessible[e.ID] = e
	}
	local := s.localProxyEngine(ctx)
	results := make([]managerResult, len(req.Items))
	engines := make([]string, len(results))
	var wg sync.WaitGroup
	limit := make(chan struct{}, 4)
	for i, item := range req.Items {
		results[i].Endpoint = item.Endpoint
		env, ok := accessible[item.Endpoint]
		if !ok {
			results[i].Error = "Environment is no longer accessible"
			continue
		}
		if env.Status == 2 {
			results[i].Error = "Environment is offline"
			continue
		}
		limit <- struct{}{}
		wg.Go(func() {
			defer func() { <-limit }()
			probe, cancel := context.WithTimeout(ctx, 12*time.Second)
			defer cancel()
			engine, err := m.VerifyEnvironment(probe, item.Endpoint)
			if err != nil {
				results[i].Error = err.Error()
				return
			}
			if engine == local {
				results[i].Error = "This engine is already connected through the local Docker proxy"
				return
			}
			engines[i] = engine
		})
	}
	wg.Wait()
	if req.Action == "test" {
		return results, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cluster, err := s.resolveNodeCluster(req.Cluster)
	if err != nil {
		return nil, err
	}
	for i, item := range req.Items {
		if results[i].Error != "" {
			continue
		}
		bound := cred
		bound.Endpoint, bound.Engine = item.Endpoint, engines[i]
		secret, err := json.Marshal(bound)
		if err != nil {
			results[i].Error = err.Error()
			continue
		}
		node := req.addNodeReq
		node.Name = strings.TrimSpace(item.Name)
		n, err := s.registerNode(node, cluster, secret, user)
		if err != nil {
			results[i].Error = err.Error()
			continue
		}
		results[i].NodeID = n.ID
	}
	return results, nil
}
