package dockercli

import (
	"context"
	"errors"
	"testing"
)

// A container mounted at /-C made the capture's tar change directory, and archive
// a folder the workload writes under the name of the next mount, a read-only
// host bind included.
func TestMemberReadsAsOption(t *testing.T) {
	for destination, want := range map[string]bool{
		"/-C":             true,
		"/--exclude=data": true,
		"-T":              true,
		"/data":           false,
		"/data/-C":        false,
		"/var/lib/-x":     false,
	} {
		if got := MemberReadsAsOption(destination); got != want {
			t.Errorf("%s: got %v, want %v", destination, got, want)
		}
	}
}

// Refused before any helper exists, so no client is needed to prove it.
func TestNoCaptureNamesAnOptionToTar(t *testing.T) {
	ctx := context.Background()
	poisoned := []string{"/-C", "/data", "/hostcron"}
	if _, err := TarVolumesFrom(ctx, nil, "target", poisoned); !errors.Is(err, ErrMountReadsAsOption) {
		t.Errorf("the full capture: want ErrMountReadsAsOption, got %v", err)
	}
	if _, err := TarVolumesExcluding(ctx, nil, "target", poisoned, []string{"data/cache"}); !errors.Is(err, ErrMountReadsAsOption) {
		t.Errorf("the capture with exclusions: want ErrMountReadsAsOption, got %v", err)
	}
	if _, err := TarVolumeEntries(ctx, nil, "target", []string{"data/a", "-C", "hostcron"}); !errors.Is(err, ErrMountReadsAsOption) {
		t.Errorf("the capture from a list: want ErrMountReadsAsOption, got %v", err)
	}
}
