package dockercli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
)

// SEC-002: a helper container has no network and only the capabilities file work needs.

func TestConfineHelperTakesAwayNetworkAndPrivileges(t *testing.T) {
	given := &container.HostConfig{VolumesFrom: []string{"target:ro"}, Binds: []string{"vol:/voldata"}}
	confined := confineHelper(given)

	if confined.NetworkMode != helperNetwork {
		t.Errorf("network = %q, want %q", confined.NetworkMode, helperNetwork)
	}
	if len(confined.CapDrop) != 1 || confined.CapDrop[0] != "ALL" {
		t.Errorf("every capability must be dropped first, got %v", confined.CapDrop)
	}
	for _, unwanted := range []string{"NET_RAW", "NET_ADMIN", "SYS_ADMIN", "SETUID", "SETGID", "SYS_CHROOT", "SYS_PTRACE"} {
		for _, added := range confined.CapAdd {
			if added == unwanted {
				t.Errorf("a helper must not hold %s", unwanted)
			}
		}
	}
	if len(confined.SecurityOpt) != 1 || confined.SecurityOpt[0] != helperNoNewPrivileges {
		t.Errorf("security options = %v", confined.SecurityOpt)
	}
	if len(confined.VolumesFrom) != 1 || len(confined.Binds) != 1 {
		t.Error("the mounts a caller asked for must be left as given")
	}
}

// unconfinedByDesign names the files that build a host configuration which is not a
// helper's, with why. Anything else that writes a HostConfig literal must pass it
// through confineHelper, so a new helper cannot quietly be given a network.
var unconfinedByDesign = map[string]string{
	"recreate.go":      "recreates the operator's own container, exactly as it was recorded",
	"verifyrestore.go": "drill and deep-verification sandboxes, which set their own isolation",
	"cloneredact.go":   "the test-clone sandbox, which sets its own isolation",
	"nvidia.go":        "the GPU probe: no network, but its capabilities are the GPU runtime's (tested below)",
}

// netnsProbe is the one helper that must share a container's network: it exists to
// look at that network and mounts nothing.
const netnsProbe = `NetworkMode: container.NetworkMode("container:" + targetID)`

// confinedLiterals are the two ways a helper's host configuration is written:
// confined for file work, or more tightly for a helper that only looks.
var confinedLiterals = []string{"confineHelper(&container.HostConfig{", "confineLooker(&container.HostConfig{"}

func writesAConfinedHostConfig(line string) bool {
	for _, literal := range confinedLiterals {
		if strings.Contains(line, literal) {
			return true
		}
	}
	return false
}

func TestEveryHelperHostConfigIsConfined(t *testing.T) {
	sources, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range sources {
		if strings.HasSuffix(source, "_test.go") || unconfinedByDesign[source] != "" {
			continue
		}
		content, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		for number, line := range strings.Split(string(content), "\n") {
			if !strings.Contains(line, "container.HostConfig{") || strings.Contains(line, netnsProbe) {
				continue
			}
			if !writesAConfinedHostConfig(line) {
				t.Errorf("%s:%d builds a host configuration that is not confined: %s", source, number+1, strings.TrimSpace(line))
			}
		}
	}
}

// ADV-06: the probes that see the most of the host must not have a network either.
func TestProbesHaveNoNetwork(t *testing.T) {
	attempts := gpuProbeHostConfigs()
	if len(attempts) != 2 {
		t.Fatalf("gpu probe attempts = %d, want the device request and the runtime", len(attempts))
	}
	for i, attempt := range attempts {
		if attempt.NetworkMode != helperNetwork {
			t.Errorf("gpu probe attempt %d has network %q", i, attempt.NetworkMode)
		}
		if len(attempt.SecurityOpt) != 1 || attempt.SecurityOpt[0] != helperNoNewPrivileges {
			t.Errorf("gpu probe attempt %d security options = %v", i, attempt.SecurityOpt)
		}
	}
	if len(attempts[0].Resources.DeviceRequests) != 1 || attempts[1].Runtime != "nvidia" {
		t.Error("the two ways of asking for a GPU must be kept")
	}
}
