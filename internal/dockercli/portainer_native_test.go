package dockercli

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPortainerNativeLogin(t *testing.T) {
	var auth, actions, reads atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth":
			if r.Method != "POST" || r.Header.Get("Authorization") != "" {
				t.Error("bad login request")
			}
			fmt.Fprintf(w, `{"jwt":"session-%d"}`, auth.Add(1))
		case "/api/endpoints":
			reads.Add(1)
			if r.Header.Get("Authorization") != "Bearer session-2" {
				w.WriteHeader(401)
				return
			}
			fmt.Fprint(w, `[{"Id":1,"Name":"direct","Type":1},{"Id":2,"Type":2,"Name":"agent"},{"Id":3,"Type":5}]`)
		case "/api/stacks/create/standalone/string":
			actions.Add(1)
			w.WriteHeader(401)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	ctx := context.Background()
	pin, err := ManagerFingerprint(ctx, server.URL)
	if err != nil || auth.Load() != 0 {
		t.Fatal("certificate probe must not authenticate", err)
	}
	creds := PortainerCredentials{Pin: strings.Repeat("a", 64), User: "test", Password: "example"}
	wrong, err := NewManager(server.URL, creds)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = wrong.Environments(ctx); err == nil || auth.Load() != 0 {
		t.Fatal("password sent to an untrusted server")
	}
	wrong.Close()
	creds.Pin = pin
	m, err := NewManager(server.URL, creds)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	envs, err := m.Environments(ctx)
	if err != nil || len(envs) != 2 || envs[1].Name != "agent" || reads.Load() != 2 {
		t.Fatal("read retry or environment filtering failed", err, envs)
	}
	if _, err = m.Environments(ctx); err != nil || auth.Load() != 2 {
		t.Error("session was not reused", err)
	}
	if err = m.Call(ctx, "stacks/create/standalone/string", struct{}{}, nil); err == nil || actions.Load() != 1 || auth.Load() != 2 {
		t.Error("deployment retried on auth failure")
	}
}

func TestPortainerNativeTokenAndEngine(t *testing.T) {
	for _, bad := range []string{"http://server", "https://user:password@host", "https://host/api", "https://host?secret", "https://host/#secret"} {
		if _, err := managerURL(bad); err == nil {
			t.Errorf("accepted invalid URL %s", bad)
		}
	}
	var writes atomic.Int32
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "example" || r.Header.Get("Authorization") != "" {
			t.Error("wrong token headers")
		}
		switch r.URL.Path {
		case "/api/endpoints/7/docker/info":
			fmt.Fprint(w, `{"ID":"another-engine"}`)
		case "/api/endpoints":
			http.Redirect(w, r, "/unexpected", http.StatusFound)
		default:
			writes.Add(1)
			w.WriteHeader(403)
		}
	}))
	defer s.Close()
	ctx := context.Background()
	pin, err := ManagerFingerprint(ctx, s.URL)
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(s.URL, PortainerCredentials{Pin: pin, Token: "example", Endpoint: 7, Engine: "expected-engine"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if _, err = m.Environments(ctx); err == nil {
		t.Error("accepted redirect")
	}
	c, err := m.dockerClient()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err = c.ContainerKill(ctx, "test", "USR1"); err == nil || writes.Load() != 0 {
		t.Fatal("request reached a reassigned endpoint")
	}
}

func TestPortainerNativeInput(t *testing.T) {
	for _, data := range [][]byte{nil, bytes.Repeat([]byte{1}, 4<<20), bytes.Repeat([]byte{255, 10, 0, 13, 77}, 1000000)} {
		var got bytes.Buffer
		count := 0
		err := stageParts(context.Background(), bytes.NewReader(data), func(part io.Reader) error {
			r := tar.NewReader(part)
			h, err := r.Next()
			if err != nil || h.Name != fmt.Sprintf("part-%012d", count) || h.Size > 4<<20 {
				t.Fatal("invalid part", h, err)
			}
			count++
			if _, err = io.Copy(&got, r); err != nil {
				return err
			}
			if _, err = r.Next(); err != io.EOF {
				t.Fatal("each upload must be a complete, single-part archive")
			}
			return nil
		})
		if err != nil || count != max(1, (len(data)+(4<<20)-1)/(4<<20)) || !bytes.Equal(data, got.Bytes()) {
			t.Fatal("invalid upload", count, err)
		}
	}
	sentinel := errors.New("failed input")
	if err := stageParts(context.Background(), brokenStage{sentinel}, func(io.Reader) error { t.Fatal("unexpected upload"); return nil }); !errors.Is(err, sentinel) {
		t.Fatal("lost upstream read failure")
	}
	if err := stageParts(context.Background(), bytes.NewReader([]byte("x")), func(io.Reader) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatal("lost upload failure")
	}
}

type brokenStage struct{ err error }

func (s brokenStage) Read([]byte) (int, error) { return 0, s.err }

func TestPortainerAgentStartLength(t *testing.T) {
	const message = `{"message":"starting container with non-empty request body was deprecated since API v1.22 and removed in v1.24"}`
	for _, tc := range []struct {
		route string
		code  int
		msg   string
		want  int
	}{
		{"containers/a/start", 400, message, 2},
		{"containers/a/start", 500, message, 1},
		{"containers/a/start", 400, "other", 1},
		{"exec/a/start", 400, message, 1},
		{"containers/a/start", 204, "", 1},
	} {
		var calls atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/endpoints/7/docker/info" {
				fmt.Fprint(w, `{"ID":"engine"}`)
				return
			}
			if r.URL.Path != "/api/endpoints/7/docker/v1.44/"+tc.route || r.Header.Get("X-API-Key") != "example" {
				t.Error("unexpected route or auth")
			}
			if calls.Add(1) == 1 {
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.msg)
				return
			}
			b, _ := io.ReadAll(r.Body)
			if string(b) != "{}" || r.ContentLength != 2 || len(r.TransferEncoding) != 0 {
				t.Error("agent request must have a fixed length")
			}
			w.WriteHeader(204)
		}))
		ctx := context.Background()
		pin, err := ManagerFingerprint(ctx, server.URL)
		if err != nil {
			t.Fatal(err)
		}
		m, err := NewManager(server.URL, PortainerCredentials{Token: "example", Pin: pin, Endpoint: 7, Engine: "engine"})
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest("POST", "http://docker/v1.44/"+tc.route, nil)
		res, err := (managerDocker{m}).RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		m.Close()
		server.Close()
		if int(calls.Load()) != tc.want || tc.want == 2 && res.StatusCode != 204 || tc.want == 1 && string(b) != tc.msg {
			t.Fatalf("%v got %d calls and %s", tc, calls.Load(), b)
		}
	}
}
