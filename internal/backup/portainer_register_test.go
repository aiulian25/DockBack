package backup

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestPortainerRegistrationPayload(t *testing.T) {
	const doc = "# original\nservices:\n  app:\n    image: alpine\n"
	members := map[string]*stackService{"app": {}}
	payload, err := registrationPayload("demo", map[string][]byte{
		"docker-compose.yml": []byte(doc),
		"stack.env":          []byte("# vars\r\nEMPTY=\r\nTOKEN=ä=b=c\r\n"),
	}, members)
	if err != nil || payload.Name != "demo" || payload.StackFileContent != doc || len(payload.Env) != 2 || payload.Env[0] != (portainerVar{"EMPTY", ""}) || payload.Env[1] != (portainerVar{"TOKEN", "ä=b=c"}) {
		t.Fatalf("original definition or variables changed: %v", err)
	}
	for name, files := range map[string]map[string][]byte{
		"missing":        {},
		"partial":        {"compose.yml": []byte("services: {app: {}, other: {}}")},
		"wrong_service":  {"compose.yml": []byte("services: {db: {}}")},
		"wrong_project":  {"compose.yml": []byte("name: other\n" + doc)},
		"include":        {"compose.yml": []byte("include: [other.yml]\n" + doc)},
		"multiple":       {"compose.yml": []byte(doc), "override.yml": []byte(doc)},
		"extra_document": {"compose.yml": []byte(doc + "---\n" + doc)},
		"duplicate":      {"compose.yml": []byte(doc), "stack.env": []byte("A=1\nA=2")},
		"malformed":      {"compose.yml": []byte(doc), "stack.env": []byte("bad line")},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := registrationPayload("demo", files, members); err == nil {
				t.Error("accepted invalid registration")
			}
		})
	}
}

type portainerRoundTrip func(*http.Request) (*http.Response, error)

func (f portainerRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPortainerRegistrationEndpoint(t *testing.T) {
	const local = `{"Id":5,"Type":1,"URL":"unix:///var/run/docker.sock"}`
	for _, tt := range []struct {
		name, endpoints, engine string
		status                  int
		ok                      bool
	}{
		{"match", "[" + local + "]", "same", 200, true},
		{"wrong engine", "[" + local + "]", "other", 200, false},
		{"ambiguous", "[" + local + "," + local + "]", "same", 200, false},
		{"none", "[]", "same", 200, false},
		{"unauthorized", "sensitive", "same", 401, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := portainerAPI{key: "fake-key", client: &http.Client{Transport: portainerRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "host.docker.internal:9443" || r.URL.Scheme != "https" || r.Header.Get("X-API-Key") != "fake-key" || r.URL.RawQuery != "" {
					t.Fatal("incorrect API destination or key handling")
				}
				body := tt.endpoints
				switch r.URL.Path {
				case "/api/endpoints":
				case "/api/endpoints/5/docker/info":
					body = `{"ID":"same"}`
				default:
					t.Fatal("unexpected request")
				}
				return &http.Response{StatusCode: tt.status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}}
			id, err := p.localEndpoint(context.Background(), tt.engine)
			if (err == nil) != tt.ok || (tt.ok && id != 5) {
				t.Fatalf("unexpected endpoint %d: %v", id, err)
			}
			if err != nil && (strings.Contains(err.Error(), "sensitive") || strings.Contains(err.Error(), "fake-key")) {
				t.Fatal("leaked response or token")
			}
		})
	}
}
