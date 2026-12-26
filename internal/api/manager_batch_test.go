package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"dockback/internal/dockercli"
)

func TestPortainerBatch(t *testing.T) {
	s := stepUpRestoreServer(t)
	var logins, probes atomic.Int32
	manager := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth" {
			logins.Add(1)
			fmt.Fprint(w, `{"jwt":"session"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer session" && r.Header.Get("X-API-Key") != "test-token" {
			w.WriteHeader(403)
			return
		}
		switch r.URL.Path {
		case "/api/endpoints":
			fmt.Fprint(w, `[{"id":1,"type":1},{"id":2,"type":2},{"id":3,"type":2,"status":2},{"id":4,"type":3},{"id":5,"type":2},{"id":6,"type":2}]`)
		case "/api/endpoints/1/docker/info", "/api/endpoints/2/docker/info":
			probes.Add(1)
			json.NewEncoder(w).Encode(map[string]string{"ID": r.URL.Path})
		case "/api/endpoints/5/docker/info":
			fmt.Fprint(w, `{"ID":"swarm","Swarm":{"LocalNodeState":"active"}}`)
		case "/api/endpoints/6/docker/info":
			w.WriteHeader(502)
		default:
			t.Errorf("unexpected probe %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer manager.Close()
	ctx := context.Background()
	pin, err := dockercli.ManagerFingerprint(ctx, manager.URL)
	if err != nil {
		t.Fatal(err)
	}
	req := managerBatch{addNodeReq: addNodeReq{Transport: "portainer", Address: manager.URL, Username: "demo", Secret: "test-pass", AuthMethod: "login", Pin: pin, Cluster: "fleet"}, Action: "test", Items: []managerItem{{2, "Agent"}, {1, "Direct"}, {3, "Down"}, {4, "Other"}, {5, "Swarm"}, {6, "Failed"}}}
	body, _ := json.Marshal(req)
	w := httptest.NewRecorder()
	s.handleManagerBatch(w, httptest.NewRequest("POST", "/api/nodes/portainer/batch", bytes.NewReader(body)))
	if w.Code != 200 || strings.Contains(w.Body.String(), req.Secret) || logins.Load() != 1 || probes.Load() != 2 {
		t.Fatal(w.Code, w.Body.String(), logins.Load(), probes.Load())
	}
	if nodes, _ := s.store.ListNodes(); len(nodes) != 0 {
		t.Fatal("test saved nodes")
	}
	req.Action = "add"
	results, err := s.runManagerBatch(ctx, req, "tester")
	if err != nil || logins.Load() != 2 || len(results) != len(req.Items) {
		t.Fatal(err, results)
	}
	for i, r := range results {
		if r.Endpoint != req.Items[i].Endpoint {
			t.Fatal("reordered results")
		}
		if i >= 2 {
			if r.Error == "" || r.NodeID != "" {
				t.Fatal("ineligible node saved", r)
			}
			continue
		}
		n, err := s.store.GetNode(r.NodeID)
		if err != nil || n.Name != req.Items[i].Name || n.Cluster != "fleet" || bytes.Contains(n.SecretEnc, []byte(req.Secret)) {
			t.Fatal("bad node", r, err)
		}
		var c dockercli.PortainerCredentials
		if json.Unmarshal(OpenNodeSecret(n.SecretEnc, s.cfg.EncryptionKey), &c) != nil || c.Engine != fmt.Sprintf("/api/endpoints/%d/docker/info", r.Endpoint) || c.Endpoint != r.Endpoint || c.Password != req.Secret || c.Pin != pin {
			t.Fatal("wrong credential binding")
		}
	}
	req.AuthMethod, req.Secret, req.Username = "token", "test-token", ""
	req.Items = []managerItem{{2, "Different"}}
	req.Address += "/"
	results, err = s.runManagerBatch(ctx, req, "tester")
	if err != nil || results[0].Error != errDuplicateEnvironment.Error() || logins.Load() != 2 {
		t.Fatal(err, results)
	}
	req.Items = append(req.Items, req.Items[0])
	if _, err = s.runManagerBatch(ctx, req, "tester"); err == nil {
		t.Fatal("accepted repeated endpoint")
	}
	if nodes, _ := s.store.ListNodes(); len(nodes) != 2 {
		t.Fatal("retry added duplicates")
	}
}
