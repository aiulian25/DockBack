package api

import (
	"dockback/internal/dockercli"
	"dockback/internal/store"
	"encoding/json"
	"strings"
	"testing"
)

func TestPortainerSavedLoginScope(t *testing.T) {
	s := stepUpRestoreServer(t)
	cred := dockercli.PortainerCredentials{User: "user", Password: "test-password", Pin: strings.Repeat("b", 64), Engine: "engine", Endpoint: 7}
	plain, _ := json.Marshal(cred)
	old := &store.Node{Transport: dockercli.TransportPortainer, Address: "https://manager:9443", SecretEnc: SealNodeSecret(plain, s.cfg.EncryptionKey)}
	req := addNodeReq{Address: old.Address, Pin: cred.Pin, Endpoint: 7, AuthMethod: "login"}
	if got, err := s.nativeCredentials(req, old); err != nil || got != cred {
		t.Fatal("failed to retain stored credentials", err)
	}
	for _, field := range []string{"address", "certificate", "user", "mode"} {
		bad := req
		switch field {
		case "address":
			bad.Address = "https://other:9443"
		case "certificate":
			bad.Pin = strings.Repeat("a", 64)
		case "user":
			bad.Username = "different"
		case "mode":
			bad.AuthMethod = "token"
		}
		if _, err := s.nativeCredentials(bad, old); err == nil {
			t.Error("reused credential after change to", field)
		}
	}
	if agentSealed(old.Transport, plain, plain) {
		t.Error("accepted unsealed credential")
	}
}
