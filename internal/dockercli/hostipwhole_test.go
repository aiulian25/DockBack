package dockercli

import (
	"encoding/json"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/go-connections/nat"
)

// FIX-067: an address is remapped as a whole, in either family.

func TestTextIsRemappedByWholeAddress(t *testing.T) {
	cases := []struct {
		name, from, to, in, want string
		changes                  int
	}{
		{"an IPv6 host in URL brackets is found", "::1", "::2",
			"URL=http://[::1]:8080/", "URL=http://[::2]:8080/", 1},
		{"a different host that starts the same way is left alone", "2001:db8::1", "2001:db8::2",
			"A=http://[2001:db8::1]/ B=http://[2001:db8::1:2]/", "A=http://[2001:db8::2]/ B=http://[2001:db8::1:2]/", 1},
		{"another spelling of the same IPv6 address is the same address", "2001:db8::1", "2001:db8::2",
			"HOST=2001:0DB8:0:0:0:0:0:1", "HOST=2001:db8::2", 1},
		{"a bare IPv6 address at the end of a sentence", "2001:db8::1", "2001:db8::2",
			"listens on 2001:db8::1.", "listens on 2001:db8::2.", 1},
		{"a name before the address, as in an extra host", "2001:db8::1", "2001:db8::2",
			"myhost:2001:db8::1", "myhost:2001:db8::2", 1},
		{"IPv4 to IPv6 before a port gains URL brackets", "192.0.2.1", "2001:db8::2",
			"URL=http://192.0.2.1:8080/", "URL=http://[2001:db8::2]:8080/", 1},
		{"IPv4 to IPv6 in a URL without a port gains them too", "192.0.2.1", "2001:db8::2",
			"URL=http://192.0.2.1/x", "URL=http://[2001:db8::2]/x", 1},
		{"IPv4 to IPv6 standing alone stays bare", "192.0.2.1", "2001:db8::2",
			"ADVERTISE=192.0.2.1", "ADVERTISE=2001:db8::2", 1},
		{"IPv6 to IPv4 loses the URL brackets", "::1", "192.0.2.9",
			"URL=http://[::1]:8080/", "URL=http://192.0.2.9:8080/", 1},
		{"IPv6 to IPv4 bare", "2001:db8::1", "192.0.2.9",
			"HOST=2001:db8::1", "HOST=192.0.2.9", 1},
		{"an IPv4 neighbour is not the address", "10.168.1.1", "10.0.0.9",
			"A=10.168.1.1 B=10.168.1.10 C=110.168.1.1 D=10.168.1.1.5", "A=10.0.0.9 B=10.168.1.10 C=110.168.1.1 D=10.168.1.1.5", 1},
		{"an IPv4 address with a port and at the end of a sentence", "10.168.1.1", "10.0.0.9",
			"tcp://10.168.1.1:2375 and 10.168.1.1.", "tcp://10.0.0.9:2375 and 10.0.0.9.", 2},
		{"an IPv4-mapped IPv6 address is not the IPv4 address", "192.0.2.1", "192.0.2.9",
			"X=::ffff:192.0.2.1", "X=::ffff:192.0.2.1", 0},
		{"an IPv4 address after a name made of hexadecimal letters", "192.0.2.1", "192.0.2.9",
			"db:192.0.2.1", "db:192.0.2.9", 1},
		{"an address inside a longer word is not one", "192.0.2.1", "192.0.2.9",
			"v192.0.2.1 192.0.2.1x", "v192.0.2.1 192.0.2.1x", 0},
		{"nothing to do", "::1", "::2", "URL=http://example/", "URL=http://example/", 0},
	}
	for _, tc := range cases {
		got, changes := RemapTextHostIP([]byte(tc.in), tc.from, tc.to)
		if string(got) != tc.want || changes != tc.changes {
			t.Errorf("%s:\n got  %q (%d)\n want %q (%d)", tc.name, got, changes, tc.want, tc.changes)
		}
		// A second run finds the source gone and changes nothing.
		again, more := RemapTextHostIP(got, tc.from, tc.to)
		if more != 0 || string(again) != string(got) {
			t.Errorf("%s: a repeated run changed %d more: %q", tc.name, more, again)
		}
	}
}

func remappedInspect(t *testing.T, from, to string, insp types.ContainerJSON) (types.ContainerJSON, int) {
	t.Helper()
	raw, err := json.Marshal(insp)
	if err != nil {
		t.Fatal(err)
	}
	out, changes, err := RemapContainerHostIP(raw, from, to)
	if err != nil {
		t.Fatal(err)
	}
	var got types.ContainerJSON
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	return got, changes
}

// The audit's case: the environment and the port binding hold the same IPv6
// source. Both must change, or the restored container advertises one address
// and listens on another.
func TestAnIPv6SourceIsRemappedInTheEnvironmentAndTheBindingAlike(t *testing.T) {
	insp := types.ContainerJSON{
		Config: &container.Config{Env: []string{"URL=http://[::1]:8080/", "OTHER=http://[::1:2]/"}},
		ContainerJSONBase: &types.ContainerJSONBase{HostConfig: &container.HostConfig{
			PortBindings: nat.PortMap{"80/tcp": []nat.PortBinding{{HostIP: "::1", HostPort: "8080"}, {HostIP: "0:0:0:0:0:0:0:1", HostPort: "8081"}, {HostIP: "::1:2", HostPort: "8082"}}},
			ExtraHosts:   []string{"db:::1", "cafe:[::1]", "other:::1:2", "plain=::1"},
		}},
	}

	got, changes := remappedInspect(t, "::1", "::2", insp)

	if got.Config.Env[0] != "URL=http://[::2]:8080/" || got.Config.Env[1] != "OTHER=http://[::1:2]/" {
		t.Errorf("environment: %v", got.Config.Env)
	}
	binds := got.HostConfig.PortBindings["80/tcp"]
	if binds[0].HostIP != "::2" || binds[1].HostIP != "::2" || binds[2].HostIP != "::1:2" {
		t.Errorf("bindings: %+v", binds)
	}
	wantHosts := []string{"db:::2", "cafe:[::2]", "other:::1:2", "plain=::2"}
	for i, want := range wantHosts {
		if got.HostConfig.ExtraHosts[i] != want {
			t.Errorf("extra host %d: got %q, want %q", i, got.HostConfig.ExtraHosts[i], want)
		}
	}
	if changes != 6 {
		t.Errorf("changes = %d, want 6 (one environment value, two bindings, three extra hosts)", changes)
	}
}

func TestAnExtraHostNamedInHexadecimalKeepsItsName(t *testing.T) {
	insp := types.ContainerJSON{ContainerJSONBase: &types.ContainerJSONBase{HostConfig: &container.HostConfig{
		ExtraHosts: []string{"db:2001:db8::1", "web:192.0.2.1"},
	}}}

	got, changes := remappedInspect(t, "2001:db8::1", "192.0.2.9", insp)

	if got.HostConfig.ExtraHosts[0] != "db:192.0.2.9" || got.HostConfig.ExtraHosts[1] != "web:192.0.2.1" || changes != 1 {
		t.Errorf("extra hosts %v, changes %d", got.HostConfig.ExtraHosts, changes)
	}
}
