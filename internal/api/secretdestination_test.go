package api

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"dockback/internal/dockercli"
	"dockback/internal/notify"
	"dockback/internal/storage"
	"dockback/internal/store"
)

// A signed-in session without the password could point an edit form, or its Test
// button, at a server of its own and leave the secret blank: the stored secret
// was filled in and sent there. Each of these routes now refuses, and the
// listener the session controls receives nothing.

const (
	savedGotifyServer = "https://gotify.example.test"
	savedWebDAVServer = "https://dav.example.test/remote.php/dav"
	savedNodeAddress  = "ssh://admin@node.example.test:22"
	webdavUser        = "backup"
	webdavPassword    = "webdavpasswordsecretpart"
	nodePassword      = "nodepasswordsecretpart"
)

// recordingPeer is a server the session controls. It counts every request.
func recordingPeer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var reached atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(peer.Close)
	return peer, &reached
}

func TestTheGotifyTokenIsNotSentToAnotherServer(t *testing.T) {
	s := notifySecretsServer(t)
	saved := secretsFixture()
	saved.Gotify.URL = savedGotifyServer
	if err := s.saveNotifyConfig(saved); err != nil {
		t.Fatal(err)
	}
	peer, reached := recordingPeer(t)
	body := `{"channel":"gotify","config":{"gotify":{"enabled":true,"url":"` + peer.URL + `"}}}`

	test := notifyRequest(s, s.handleTestNotify, http.MethodPost, "/api/notifications/test", body)
	save := notifyRequest(s, s.handleSetNotify, http.MethodPut, "/api/notifications", `{"gotify":{"enabled":true,"url":"`+peer.URL+`"}}`)

	for name, rec := range map[string]*httptest.ResponseRecorder{"send test": test, "save": save} {
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), errGotifyTokenMoves.Error()) {
			t.Errorf("%s: want the token refused, got %d %s", name, rec.Code, rec.Body.String())
		}
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("the session's server received %d request(s)", n)
	}
	if got := storedNotify(t, s); got.Gotify.URL != savedGotifyServer || got.Gotify.Token != gotifySecret {
		t.Fatalf("the saved Gotify setting changed: %q", got.Gotify.URL)
	}
}

func TestKeepStoredSecretsFollowsTheServer(t *testing.T) {
	var stored notify.Config
	stored.Gotify.URL, stored.Gotify.Token = savedGotifyServer, gotifySecret
	stored.Email.Host, stored.Email.Port, stored.Email.Password = "smtp.example.test", 587, smtpSecret

	cases := []struct {
		name string
		edit func(*notify.Config)
		want error
	}{
		{"the same servers keep both", func(c *notify.Config) {}, nil},
		{"another path on the same Gotify server keeps the token", func(c *notify.Config) { c.Gotify.URL = savedGotifyServer + "/gotify" }, nil},
		{"a new token goes anywhere", func(c *notify.Config) { c.Gotify.URL, c.Gotify.Token = "https://other.example.test", "new-token" }, nil},
		{"no Gotify server sends nothing", func(c *notify.Config) { c.Gotify.URL = "" }, nil},
		{"another Gotify server", func(c *notify.Config) { c.Gotify.URL = "https://other.example.test" }, errGotifyTokenMoves},
		{"the same Gotify host over plain http", func(c *notify.Config) { c.Gotify.URL = "http://gotify.example.test" }, errGotifyTokenMoves},
		{"another mail server", func(c *notify.Config) { c.Email.Host = "mail.other.test" }, errEmailPasswordMoves},
		{"another mail port", func(c *notify.Config) { c.Email.Port = 25 }, errEmailPasswordMoves},
	}
	for _, tc := range cases {
		edit := stored
		edit.Gotify.Token, edit.Email.Password = "", ""
		tc.edit(&edit)
		if err := keepStoredSecrets(&edit, stored); err != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}
}

func storedWebDAVDestination(t *testing.T, s *Server) *store.Destination {
	t.Helper()
	enc, err := s.encryptDestConfig(map[string]string{"url": savedWebDAVServer, "username": webdavUser, "password": webdavPassword})
	if err != nil {
		t.Fatal(err)
	}
	d := &store.Destination{Name: "nas", Type: storage.TypeWebDAV, Enabled: true, ConfigEnc: enc}
	if err := s.store.CreateDestination(d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestADestinationPasswordIsNotSentToAnotherServer(t *testing.T) {
	s, _, _ := twofaServer(t)
	d := storedWebDAVDestination(t, s)
	peer, reached := recordingPeer(t)
	body := `{"name":"nas","config":{"url":"` + peer.URL + `","username":"` + webdavUser + `","password":""}}`

	for name, handler := range map[string]http.HandlerFunc{"test": s.handleTestDestinationByID, "save": s.handleUpdateDestination} {
		r := httptest.NewRequest(http.MethodPost, "/api/destinations/"+d.ID, strings.NewReader(body))
		r.SetPathValue("id", d.ID)
		rec := httptest.NewRecorder()
		handler(rec, r)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "password") {
			t.Errorf("%s: want the password refused, got %d %s", name, rec.Code, rec.Body.String())
		}
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("the session's server received %d request(s)", n)
	}
	got, err := s.store.GetDestination(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cfg, _ := s.decryptDestConfig(got); cfg["url"] != savedWebDAVServer {
		t.Fatalf("the saved destination now points at %q", cfg["url"])
	}
}

func TestDestSecretsMoved(t *testing.T) {
	cur := map[string]string{"host": "nas.example.test", "port": "22", "password": webdavPassword, destPinKey: "ssh-ed25519 AAAA"}
	cases := []struct {
		name string
		in   map[string]string
		want bool
	}{
		{"the same host keeps the password", map[string]string{"host": "nas.example.test", "path": "/new"}, false},
		{"a field left out is unchanged", map[string]string{"path": "/new"}, false},
		{"a new password goes to a new host", map[string]string{"host": "other.example.test", "password": "new"}, false},
		{"a new host with the saved password", map[string]string{"host": "other.example.test"}, true},
		{"a new port with the saved password", map[string]string{"port": "2222"}, true},
		{"turning off TLS checks with the saved password", map[string]string{"insecure": "true"}, true},
	}
	for _, tc := range cases {
		kept, changed := destSecretsMoved(cur, tc.in)
		if moved := len(kept) > 0; moved != tc.want {
			t.Errorf("%s: kept %v changed %v, want moved=%v", tc.name, kept, changed, tc.want)
		}
		if len(kept) > 0 && strings.Contains(strings.Join(kept, ","), destPinKey) {
			t.Errorf("%s: the host key pin is not a credential to type again", tc.name)
		}
	}
}

func TestANodeCredentialIsNotSentToAnotherAddress(t *testing.T) {
	s, _, _ := twofaServer(t)
	node := &store.Node{ID: "node-1", Name: "node", Transport: dockercli.TransportSSH, Address: savedNodeAddress,
		SecretEnc: SealNodeSecret(sshSecretBlob("", "", nodePassword), s.cfg.EncryptionKey)}
	if err := s.store.UpsertNode(node); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var reached atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			reached.Add(1)
			conn.Close()
		}
	}()
	body := `{"id":"node-1","name":"node","transport":"ssh","address":"ssh://admin@` + listener.Addr().String() + `","auth_method":"password"}`

	for name, handler := range map[string]http.HandlerFunc{"test": s.handleTestNode, "save": s.handleUpdateNode} {
		r := httptest.NewRequest(http.MethodPost, "/api/nodes/node-1", strings.NewReader(body))
		r.SetPathValue("id", "node-1")
		rec := httptest.NewRecorder()
		handler(rec, r)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), errNodeSecretMoves) {
			t.Errorf("%s: want the credential refused, got %d %s", name, rec.Code, rec.Body.String())
		}
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("the session's address received %d connection(s)", n)
	}
	if got, _ := s.store.GetNode("node-1"); got.Address != savedNodeAddress {
		t.Fatalf("the saved node now points at %q", got.Address)
	}
}

func TestNodeCredentialTyped(t *testing.T) {
	storedKey := dockercli.SSHCreds{Key: []byte("saved key")}
	cases := []struct {
		name string
		req  addNodeReq
		want bool
	}{
		{"a blank key", addNodeReq{Transport: dockercli.TransportSSH}, false},
		{"a new key", addNodeReq{Transport: dockercli.TransportSSH, Secret: "new key"}, true},
		{"a new password with password auth", addNodeReq{Transport: dockercli.TransportSSH, AuthMethod: "password", Password: "new"}, true},
		{"a new password while the key is used", addNodeReq{Transport: dockercli.TransportSSH, AuthMethod: "key", Password: "new"}, false},
		{"a blank mTLS bundle", addNodeReq{Transport: "tls"}, false},
	}
	for _, tc := range cases {
		if got := nodeCredentialTyped(tc.req, storedKey); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
