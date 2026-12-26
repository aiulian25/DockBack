package dockercli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
)

// A DR restore used to recreate every missing network as a bare bridge, dropping
// the subnet, the container's pinned address, and the `internal` isolation flag.
// These tests pin the three properties that fix depends on: the recorded
// definition is carried into CreateOptions, an existing network is never
// mutated, and a container that was NOT pinned stays dynamic.

func TestNetworkSpecPoolsFlattenAndExpand(t *testing.T) {
	// The common case: one pool, recorded flat, no duplication in the manifest.
	single := NetworkSpec{Name: "web", Subnet: "172.20.0.0/16", Gateway: "172.20.0.1"}
	pools := single.allPools()
	if len(pools) != 1 || pools[0].Subnet != "172.20.0.0/16" || pools[0].Gateway != "172.20.0.1" {
		t.Fatalf("a flat single pool must expand to one pool: %+v", pools)
	}

	// Dual-stack: every pool is kept, and Pools wins over the flattened primary.
	dual := NetworkSpec{
		Name: "web", Subnet: "172.20.0.0/16",
		Pools: []NetworkPool{{Subnet: "172.20.0.0/16"}, {Subnet: "fd00::/64"}},
	}
	if got := dual.allPools(); len(got) != 2 || got[1].Subnet != "fd00::/64" {
		t.Fatalf("a dual-stack network must keep both pools: %+v", got)
	}

	// A network with no IPAM at all claims none.
	if got := (NetworkSpec{Name: "plain"}).allPools(); len(got) != 0 {
		t.Fatalf("a network with no IPAM must report no pools, got %+v", got)
	}
}

// The isolation flag is the property whose silent loss matters most: a network
// deliberately cut off from the outside must not come back with egress.
func TestDiffNetworkReportsLostIsolation(t *testing.T) {
	recorded := NetworkSpec{Name: "backend", Driver: "bridge", Subnet: "172.20.0.0/16", Internal: true}
	existing := network.Inspect{
		Name: "backend", Driver: "bridge", Internal: false,
		IPAM: network.IPAM{Config: []network.IPAMConfig{{Subnet: "172.20.0.0/16"}}},
	}
	warns := diffNetwork(recorded, existing)
	if len(warns) != 1 {
		t.Fatalf("a differing network must produce exactly one warning, got %v", warns)
	}
	w := warns[0]
	for _, want := range []string{"backend", "internal", "recorded true", "host has false", "left UNCHANGED"} {
		if !strings.Contains(w, want) {
			t.Fatalf("the warning must state %q: %s", want, w)
		}
	}
}

func TestDiffNetworkReportsSubnetMismatch(t *testing.T) {
	recorded := NetworkSpec{Name: "web", Subnet: "172.20.0.0/16"}
	existing := network.Inspect{
		Name: "web", IPAM: network.IPAM{Config: []network.IPAMConfig{{Subnet: "10.5.0.0/24"}}},
	}
	warns := diffNetwork(recorded, existing)
	if len(warns) != 1 || !strings.Contains(warns[0], "172.20.0.0/16") || !strings.Contains(warns[0], "10.5.0.0/24") {
		t.Fatalf("both subnets must be named: %v", warns)
	}
}

// An identical network must be silent — a warning on every restore would train
// the operator to ignore them.
func TestDiffNetworkSilentWhenMatching(t *testing.T) {
	recorded := NetworkSpec{Name: "web", Driver: "bridge", Subnet: "172.20.0.0/16", Internal: true}
	existing := network.Inspect{
		Name: "web", Driver: "bridge", Internal: true,
		IPAM: network.IPAM{Config: []network.IPAMConfig{{Subnet: "172.20.0.0/16"}}},
	}
	if w := diffNetwork(recorded, existing); len(w) != 0 {
		t.Fatalf("a matching network must produce no warning, got %v", w)
	}
	// A legacy record (nothing known) must also stay silent rather than warning
	// about every property it simply didn't capture.
	if w := diffNetwork(NetworkSpec{Name: "web"}, existing); len(w) != 0 {
		t.Fatalf("an empty record must not warn: %v", w)
	}
}

// A container that was never pinned must stay dynamic. Pinning a lease it never
// asked for would make it fail to restore the moment that address is in use.
func TestEndpointIPAMOnlyForRecordedStaticAddresses(t *testing.T) {
	if ipam := endpointIPAM(NetworkSpec{Name: "web"}); ipam != nil {
		t.Fatalf("a dynamic container must get no address config, got %+v", ipam)
	}
	ipam := endpointIPAM(NetworkSpec{Name: "web", IPv4: "172.20.0.5"})
	if ipam == nil || ipam.IPv4Address != "172.20.0.5" {
		t.Fatalf("a pinned address must be carried: %+v", ipam)
	}
	if ipam.IPv6Address != "" {
		t.Fatalf("an absent IPv6 address must stay empty: %+v", ipam)
	}
	// IPv6-only pinning is still pinning.
	if ipam := endpointIPAM(NetworkSpec{Name: "web", IPv6: "fd00::5"}); ipam == nil || ipam.IPv6Address != "fd00::5" {
		t.Fatalf("an IPv6-only pin must be carried: %+v", ipam)
	}
}

// Docker's built-in modes exist on every host and must never be recreated.
func TestEnsureNetworkSpecSkipsBuiltIns(t *testing.T) {
	for _, name := range []string{"bridge", "host", "none", "default", ""} {
		if w := ensureNetworkSpec(nil, nil, NetworkSpec{Name: name}); w != nil {
			t.Fatalf("%q is a built-in and must be skipped without touching Docker, got %v", name, w)
		}
	}
}

// Exercise the Docker client's real request encoding and error handling,
// without a socket or a running daemon.
type networkRequests struct {
	inspectStatus int
	refusals      []string
	creates       []network.CreateRequest
}

func (r *networkRequests) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/networks/"):
		w.WriteHeader(r.inspectStatus)
		_, _ = w.WriteString(`{"message":"inspect failed","Name":"homepage_default","Driver":"bridge"}`)
	case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/networks/create"):
		var create network.CreateRequest
		if err := json.NewDecoder(req.Body).Decode(&create); err != nil {
			return nil, err
		}
		r.creates = append(r.creates, create)
		if len(r.creates) <= len(r.refusals) {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": r.refusals[len(r.creates)-1]})
		} else {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.WriteString(`{"Id":"created-network"}`)
		}
	default:
		panic("unexpected Docker request " + req.Method + " " + req.URL.Path)
	}
	return w.Result(), nil
}

func (r *networkRequests) restore(t *testing.T, spec NetworkSpec) string {
	t.Helper()
	c, err := client.NewClientWithOpts(client.WithVersion("1.44"), client.WithHTTPClient(&http.Client{Transport: r}))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return strings.Join(ensureNetworkSpec(context.Background(), c, spec), "\n")
}

const poolOverlap = "invalid pool request: Pool overlaps with other one on this address space"

func TestEnsureNetworkSpecOverlapPreservesComposeAndIsolation(t *testing.T) {
	spec := NetworkSpec{
		Name: "homepage_default", Driver: "bridge", Scope: "local",
		Internal: true, Attachable: true, EnableIPv6: true,
		Subnet: "172.20.0.0/16", Gateway: "172.20.0.1",
		Labels: map[string]string{
			"com.docker.compose.project":     "homepage",
			"com.docker.compose.network":     "default",
			"com.docker.compose.config-hash": "original",
		},
		Options: map[string]string{"com.docker.network.driver.mtu": "1400"},
	}
	r := &networkRequests{inspectStatus: http.StatusNotFound, refusals: []string{poolOverlap}}
	warning := r.restore(t, spec)
	if !strings.Contains(warning, spec.Name) || !strings.Contains(warning, spec.Subnet) || !strings.Contains(warning, "automatic") {
		t.Fatalf("missing changed subnet warning: %q", warning)
	}
	if len(r.creates) != 2 {
		t.Fatalf("wanted one retry after the overlap, got %+v", r.creates)
	}
	want := network.CreateRequest{Name: spec.Name, CreateOptions: network.CreateOptions{
		Driver: spec.Driver, Scope: spec.Scope, Internal: true, Attachable: true, EnableIPv6: &spec.EnableIPv6,
		Labels: spec.Labels, Options: spec.Options,
		IPAM: &network.IPAM{Config: []network.IPAMConfig{{Subnet: spec.Subnet, Gateway: spec.Gateway}}},
	}}
	for i, got := range r.creates {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("create %d: got %+v, want %+v", i, got, want)
		}
		want.IPAM = nil
	}
}

func TestEnsureNetworkSpecAvoidsUnsafeFallbacks(t *testing.T) {
	spec := NetworkSpec{Name: "homepage_default", Driver: "bridge", Internal: true, Subnet: "172.20.0.0/16"}
	for _, tc := range []struct {
		name string
		edit func(*NetworkSpec)
	}{
		{"static v4", func(s *NetworkSpec) { s.IPv4 = "172.20.0.11" }},
		{"static v6", func(s *NetworkSpec) { s.IPv6 = "fd00::11" }},
		{"explicit range", func(s *NetworkSpec) { s.IPRange = "172.20.0.0/24" }},
		{"multiple pools", func(s *NetworkSpec) { s.Pools = []NetworkPool{{Subnet: s.Subnet}, {Subnet: "fd00::/64"}} }},
		{"no subnet", func(s *NetworkSpec) { s.Subnet = "" }},
		{"other driver", func(s *NetworkSpec) { s.Driver = "macvlan" }},
		{"nonlocal", func(s *NetworkSpec) { s.Scope = "swarm" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := spec
			tc.edit(&s)
			r := &networkRequests{inspectStatus: http.StatusNotFound, refusals: []string{poolOverlap}}
			if msg := r.restore(t, s); len(r.creates) != 1 || !strings.Contains(msg, poolOverlap) {
				t.Fatalf("unexpected fallback or missing failure: %+v, %q", r.creates, msg)
			}
		})
	}
	for _, status := range []int{http.StatusOK, http.StatusInternalServerError} {
		r := &networkRequests{inspectStatus: status}
		if msg := r.restore(t, spec); len(r.creates) != 0 || msg == "" {
			t.Fatalf("inspect status %d: expected warning without creation, got %+v, %q", status, r.creates, msg)
		}
	}
	for _, refusals := range [][]string{{"driver refused"}, {poolOverlap, "automatic allocation failed"}} {
		r := &networkRequests{inspectStatus: http.StatusNotFound, refusals: refusals}
		msg := r.restore(t, spec)
		if len(r.creates) != len(refusals) {
			t.Fatalf("unexpected retries after %v: %+v", refusals, r.creates)
		}
		for _, err := range refusals {
			if !strings.Contains(msg, err) {
				t.Errorf("warning %q lost the cause %q", msg, err)
			}
		}
	}
}
