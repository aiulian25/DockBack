package backup

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestPortainerAgentIsolation(t *testing.T) {
	ctx := context.Background()
	endpoints := `[{"Id":1,"Type":1},{"Id":2,"Type":2},{"Id":3,"Type":2}]`
	engine, other := "remote", "other"
	stack := `{"Id":4,"Name":"camera","EndpointId":2,"ProjectPath":"/data/compose/4"}`
	p := portainerAPI{key: "test", certificate: "pin", client: &http.Client{Transport: portainerRoundTrip(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Path {
		case "/api/endpoints":
			body = endpoints
		case "/api/endpoints/2/docker/info":
			body = `{"ID":"` + engine + `"}`
		case "/api/endpoints/3/docker/info":
			body = `{"ID":"` + other + `"}`
		case "/api/stacks/4":
			body = stack
		default:
			t.Fatal("unexpected route", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
	link, err := p.matchAgent(ctx, "manager-b", "remote")
	if err != nil || link.Manager != "manager-b" || link.Endpoint != 2 || link.Certificate != "pin" || link.Token != "test" {
		t.Fatal("invalid agent binding", err)
	}
	if _, err = p.boundEndpoint(ctx, link, "remote"); err != nil {
		t.Fatal(err)
	}
	if _, err = p.matchAgent(ctx, "local", "missing"); err == nil {
		t.Error("accepted unrelated engine")
	}
	other = "remote"
	if _, err = p.matchAgent(ctx, "manager-b", "remote"); err == nil {
		t.Error("accepted ambiguous agents")
	}
	engine = "replaced"
	if _, err = p.boundEndpoint(ctx, link, "remote"); err == nil {
		t.Error("accepted reassigned endpoint")
	}
	engine = "remote"
	if _, err = p.boundEndpoint(ctx, link, "different"); err == nil {
		t.Error("accepted different SSH host")
	}
	p.certificate = "changed"
	if _, err = p.boundEndpoint(ctx, link, "remote"); err == nil {
		t.Error("accepted different manager")
	}
	if err = p.checkAgentStack(ctx, 4, 2, "/data/compose/4", "camera", &Manifest{}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{"Id":4,"Name":"camera","EndpointId":3,"ProjectPath":"/data/compose/4"}`, `{"Id":4,"Name":"other","EndpointId":2,"ProjectPath":"/data/compose/4"}`, `{"Id":4,"Name":"camera","EndpointId":2,"ProjectPath":"/data/compose/5"}`} {
		stack = bad
		if err = p.checkAgentStack(ctx, 4, 2, "/data/compose/4", "camera", &Manifest{}); err == nil {
			t.Error("accepted unrelated stack", bad)
		}
	}
}
