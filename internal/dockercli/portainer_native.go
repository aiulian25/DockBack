package dockercli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"dockback/internal/egress"
	"github.com/docker/docker/client"
)

const TransportPortainer = "portainer"
const portainerHost = "tcp://portainer.invalid:2375"

// PortainerCredentials lives only in the encrypted node record. Never serialize
// it into the public node view, a URL, the audit stream or a Docker request.
type PortainerCredentials struct {
	User, Password, Token, Pin, Engine string
	Endpoint                           int
}

type Environment struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Type   int    `json:"type"`
	Status int    `json:"status"`
}

type Manager struct {
	base  string
	creds PortainerCredentials
	tr    *http.Transport
	mu    sync.Mutex
	jwt   string
	renew time.Time
}

func managerURL(address string) (*url.URL, error) {
	u, err := url.Parse(address)
	if err != nil || strings.ContainsAny(address, "?#") || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("enter the Portainer HTTPS origin including its port, without a path or credentials")
	}
	return u, nil
}

func managerTLS(u *url.URL, pin string) *tls.Config {
	return &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12,
		// The first handshake only displays the fingerprint. Subsequent handshakes
		// require that exact, unexpired certificate before any credential is sent.
		InsecureSkipVerify: true, VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("Portainer did not present a certificate")
			}
			cert := cs.PeerCertificates[0]
			if time.Now().Before(cert.NotBefore) || time.Now().After(cert.NotAfter) {
				return errors.New("Portainer certificate expired or not yet valid")
			}
			if pin != "" && fmt.Sprintf("%x", sha256.Sum256(cert.Raw)) != pin {
				return errors.New("Portainer certificate changed. Verify the new fingerprint before reconnecting")
			}
			return nil
		}}
}

func ManagerFingerprint(ctx context.Context, address string) (string, error) {
	u, err := managerURL(address)
	if err != nil {
		return "", err
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	c, err := egress.GuardDialDefault(nil)(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return "", err
	}
	defer c.Close()
	t := tls.Client(c, managerTLS(u, ""))
	if err = t.HandshakeContext(ctx); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(t.ConnectionState().PeerCertificates[0].Raw)), nil
}

func NewManager(address string, cred PortainerCredentials) (*Manager, error) {
	u, err := managerURL(address)
	if err != nil {
		return nil, err
	}
	if len(cred.Pin) != 64 {
		return nil, errors.New("verify the manager certificate first")
	}
	if cred.Token != "" {
		if cred.User != "" || cred.Password != "" || strings.ContainsAny(cred.Token, "\r\n") {
			return nil, errors.New("choose a single Portainer authentication method")
		}
	} else if cred.User == "" || cred.Password == "" {
		return nil, errors.New("enter a Portainer login or access token")
	}
	return &Manager{base: "https://" + u.Host + "/api/", creds: cred, tr: &http.Transport{DialContext: egress.GuardDialDefault(nil), TLSClientConfig: managerTLS(u, cred.Pin), TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 60 * time.Second, MaxIdleConnsPerHost: 12}}, nil
}

func (m *Manager) Close() { m.tr.CloseIdleConnections() }

func (m *Manager) EndpointID() int { return m.creds.Endpoint }

func (m *Manager) authorize(ctx context.Context, h http.Header) error {
	if m.creds.Token != "" {
		h.Set("X-API-Key", m.creds.Token)
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.jwt == "" || time.Now().After(m.renew) {
		if time.Now().Before(m.renew) {
			return errors.New("Portainer login failed. Check the credentials or use an API token")
		}
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		data, _ := json.Marshal(map[string]string{"username": m.creds.User, "password": m.creds.Password})
		r, err := http.NewRequestWithContext(ctx, "POST", m.base+"auth", bytes.NewReader(data))
		if err != nil {
			return err
		}
		r.Header.Set("Content-Type", "application/json")
		res, err := m.tr.RoundTrip(r)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		var body struct{ JWT string }
		if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&body) != nil || body.JWT == "" {
			m.jwt = ""
			m.renew = time.Now().Add(time.Minute)
			return errors.New("Portainer login failed. Check credentials or use an API token for MFA or SSO")
		}
		m.jwt = body.JWT
		m.renew = time.Now().Add(30 * time.Minute)
	}
	h.Set("Authorization", "Bearer "+m.jwt)
	return nil
}

func (m *Manager) send(r *http.Request) (*http.Response, error) {
	r.Header.Del("X-API-Key")
	r.Header.Del("Authorization")
	r.Header.Del("Cookie")
	if err := m.authorize(r.Context(), r.Header); err != nil {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, err
	}
	res, err := m.tr.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	if res.StatusCode == 401 && m.creds.Token == "" {
		m.mu.Lock()
		if r.Header.Get("Authorization") == "Bearer "+m.jwt {
			m.jwt = ""
			m.renew = time.Time{}
		}
		m.mu.Unlock()
		// Only repeat a bodyless read. Never replay an action or upload.
		if r.Method == "GET" && r.Body == nil {
			res.Body.Close()
			retry := r.Clone(r.Context())
			if err := m.authorize(r.Context(), retry.Header); err != nil {
				return nil, err
			}
			return m.tr.RoundTrip(retry)
		}
	}
	return res, nil
}

// Call uses the pinned origin directly. RoundTrip never follows redirects.
func (m *Manager) Call(ctx context.Context, route string, input, out any) error {
	method := "GET"
	if input != nil {
		method = "POST"
	}
	return m.Request(ctx, method, route, input, out)
}

// Request sends a manager API operation through the same pinned transport.
func (m *Manager) Request(ctx context.Context, method, route string, input, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	r, err := http.NewRequestWithContext(ctx, method, m.base+route, body)
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	res, err := m.send(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("Portainer %s %s returned HTTP %d. Check environment access", method, route, res.StatusCode)
	}
	if err = json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(out); err != nil {
		return errors.New("unexpected Portainer API response")
	}
	return nil
}

func (m *Manager) Environments(ctx context.Context) ([]Environment, error) {
	var all []Environment
	if err := m.Call(ctx, "endpoints", nil, &all); err != nil {
		return nil, err
	}
	result := make([]Environment, 0, len(all))
	for _, e := range all {
		if e.ID > 0 && (e.Type == 1 || e.Type == 2) {
			result = append(result, e)
		}
	}
	return result, nil
}

func (m *Manager) Verify(ctx context.Context) (string, error) {
	return m.VerifyEnvironment(ctx, m.creds.Endpoint)
}

// VerifyEnvironment lets discovery check multiple environments with one
// authenticated session. An enrolled manager remains bound to its own endpoint.
func (m *Manager) VerifyEnvironment(ctx context.Context, id int) (string, error) {
	if id <= 0 || (m.creds.Endpoint != 0 && id != m.creds.Endpoint) {
		return "", errors.New("select a Docker environment")
	}
	var info struct {
		ID    string
		Swarm struct{ LocalNodeState string }
	}
	if err := m.Call(ctx, fmt.Sprintf("endpoints/%d/docker/info", id), nil, &info); err != nil {
		return "", err
	}
	if info.ID == "" || m.creds.Engine != "" && m.creds.Engine != info.ID {
		return "", errors.New("Portainer environment no longer matches the enrolled Docker engine")
	}
	if info.Swarm.LocalNodeState == "active" {
		return "", errors.New("select a standalone Docker environment")
	}
	return info.ID, nil
}

type managerDocker struct{ m *Manager }

func (d managerDocker) RoundTrip(r *http.Request) (*http.Response, error) {
	m := d.m
	if _, err := m.Verify(r.Context()); err != nil {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, err
	}
	req := r.Clone(r.Context())
	u, err := url.Parse(fmt.Sprintf("%sendpoints/%d/docker%s", m.base, m.creds.Endpoint, r.URL.RequestURI()))
	if err != nil {
		return nil, err
	}
	req.URL = u
	req.Host = u.Host
	res, err := m.send(req)
	if err == nil && retryAgentStart(req, res) {
		res.Body.Close()
		retry := req.Clone(req.Context())
		retry.Body = io.NopCloser(strings.NewReader("{}"))
		retry.ContentLength = 2
		retry.TransferEncoding = nil
		retry.Header.Set("Content-Type", "application/json")
		res, err = m.send(retry)
	}
	if err == nil && res.StatusCode >= 300 && res.StatusCode < 400 && res.StatusCode != 304 {
		res.Body.Close()
		return nil, errors.New("refusing a Portainer redirect")
	}
	return res, err
}

func (m *Manager) dockerClient() (*client.Client, error) {
	return client.NewClientWithOpts(client.WithHost(portainerHost), client.WithHTTPClient(&http.Client{Transport: managerDocker{m}}), client.WithAPIVersionNegotiation())
}

func ManagerFor(spec NodeConn) (*Manager, error) {
	var cred PortainerCredentials
	if spec.Transport != TransportPortainer || json.Unmarshal(spec.Secret, &cred) != nil || cred.Engine == "" || cred.Endpoint < 1 {
		return nil, errors.New("invalid Portainer node credentials")
	}
	return NewManager(spec.Address, cred)
}

func (r *Registry) Manager(id string) (*Manager, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.managers[id]
	return m, ok
}

// Some Portainer agents forward an empty POST as chunked. Docker treats
// unknown length as a nonempty start request and rejects it before starting
// the container. Retry only this specific pre-start rejection with a fixed
// two-byte JSON object. Never replay an ambiguous failure or an exec.
func retryAgentStart(req *http.Request, res *http.Response) bool {
	if req.Method != http.MethodPost || res.StatusCode != http.StatusBadRequest || req.ContentLength != 0 || (req.Body != nil && req.Body != http.NoBody) {
		return false
	}
	parts := strings.Split(req.URL.Path, "/")
	n := len(parts)
	if n < 4 || parts[n-3] != "containers" || parts[n-2] == "" || parts[n-1] != "start" {
		return false
	}
	const msg = "starting container with non-empty request body was deprecated since API v1.22 and removed in v1.24"
	// Leave even an unrelated or truncated 400 readable by the Docker SDK.
	br := bufio.NewReader(res.Body)
	res.Body = struct {
		io.Reader
		io.Closer
	}{br, res.Body}
	prefix, _ := br.Peek(4096)
	var data struct{ Message string }
	return json.Unmarshal(prefix, &data) == nil && data.Message == msg
}
