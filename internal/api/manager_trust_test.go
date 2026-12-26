package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"dockback/internal/config"
	"dockback/internal/dockercli"
	"dockback/internal/store"
)

func TestPortainerTrustPersistsBeforeEnrollment(t *testing.T) {
	// TLS handshakes only. A trust decision must never send a login or token.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected HTTP request", r.URL.Path) })
	m := httptest.NewTLSServer(handler)
	defer m.Close()
	other := httptest.NewTLSServer(handler)
	defer other.Close()
	db := filepath.Join(t.TempDir(), "trust.db")
	open := func() *Server {
		st, err := store.Open(db)
		if err != nil {
			t.Fatal(err)
		}
		return &Server{store: st, cfg: &config.Config{}}
	}
	s := open()
	post := func(fn http.HandlerFunc, req any, status int) map[string]any {
		data, _ := json.Marshal(req)
		w := httptest.NewRecorder()
		fn(w, httptest.NewRequest("POST", "/", bytes.NewReader(data)))
		if w.Code != status {
			t.Fatalf("expected %d, got %d %s", status, w.Code, w.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	probe := func(address string, trusted, changed bool) string {
		out := post(s.handleManagerDiscovery, addNodeReq{Address: address, Transport: "portainer"}, 200)
		if out["trusted"] != trusted || out["changed"] != changed {
			t.Fatalf("unexpected trust state %v", out)
		}
		return out["fingerprint"].(string)
	}
	pin := probe(m.URL, false, false)
	approve := map[string]string{"address": m.URL + "/", "portainer_pin": pin}
	post(s.handleTrustManager, approve, 200)
	s.store.Close()
	s = open()
	defer s.store.Close()
	probe(m.URL, true, false)
	// httptest presents the same certificate on both ports.
	if probe(other.URL, false, false) != pin {
		t.Fatal("expected identical test certificates")
	}
	stale := strings.Repeat("a", 64)
	if err := s.store.SetSetting("portainer.trust."+managerOrigin(m.URL), stale); err != nil {
		t.Fatal(err)
	}
	probe(m.URL, false, true)
	post(s.handleTrustManager, map[string]string{"address": m.URL, "portainer_pin": stale}, 409)
	probe(m.URL, false, true)
	post(s.handleTrustManager, approve, 200)
	probe(m.URL, true, false)
}

func TestPortainerTrustRecognizesExistingPins(t *testing.T) {
	s := stepUpRestoreServer(t)
	addr := "https://Manager.example:443/"
	pin := strings.Repeat("a", 64)
	raw, _ := json.Marshal(dockercli.PortainerCredentials{Pin: pin, Endpoint: 1, Token: "example"})
	node := &store.Node{ID: "one", Name: "one", Transport: dockercli.TransportPortainer, Address: addr, SecretEnc: SealNodeSecret(raw, s.cfg.EncryptionKey)}
	if err := s.store.UpsertNode(node); err != nil {
		t.Fatal(err)
	}
	if got, err := s.managerTrust("https://manager.example"); err != nil || got != pin {
		t.Fatal("did not recognize pinned node", err)
	}
	if got, err := s.managerTrust("https://other.example"); err != nil || got != "" {
		t.Fatal("trusted another host", err)
	}
	replacement := strings.Repeat("b", 64)
	if err := s.store.SetSetting("portainer.trust."+managerOrigin(addr), replacement); err != nil {
		t.Fatal(err)
	}
	if got, err := s.managerTrust(addr); err != nil || got != replacement {
		t.Fatal("stale node overrode explicit trust", err)
	}
	if _, err := s.nativeCredentials(addNodeReq{Address: addr, Pin: replacement, AuthMethod: "token"}, node); err == nil {
		t.Fatal("reused saved token after replacement")
	}
}
