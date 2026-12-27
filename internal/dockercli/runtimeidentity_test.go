package dockercli

import (
	"context"
	"slices"
	"testing"
)

func TestRuntimeIdentityUsesDestinationAccountsAndGroups(t *testing.T) {
	passwd := "root:x:0:0:root:/root:/bin/sh\napp:x:1234:2345::/:/bin/sh\n"
	groups := "root:x:0:\napp:x:2345:\nmedia:x:3456:app\nextra:x:4567:\n"
	for _, tc := range []struct {
		user string
		add  []string
		want RuntimeIdentity
		bad  bool
	}{
		{"1234:2345", []string{"3456"}, RuntimeIdentity{"1234", "2345", []string{"3456"}}, false},
		{"1234", nil, RuntimeIdentity{"1234", "2345", []string{"3456"}}, false},
		{"app", []string{"extra", "3456"}, RuntimeIdentity{"1234", "2345", []string{"3456", "4567"}}, false},
		// An explicit primary group suppresses implicit memberships, as Docker's
		// USER user:group semantics require. group_add remains explicit.
		{"app:app", []string{"extra"}, RuntimeIdentity{"1234", "2345", []string{"4567"}}, false},
		{"1234:extra", nil, RuntimeIdentity{"1234", "4567", nil}, false},
		{"7777", nil, RuntimeIdentity{"7777", "0", nil}, false},
		{"absent", nil, RuntimeIdentity{}, true},
		{"app:absent", nil, RuntimeIdentity{}, true},
		{"app", []string{"absent"}, RuntimeIdentity{}, true},
	} {
		t.Run(tc.user, func(t *testing.T) {
			got, err := resolveRuntimeIdentity(tc.user, tc.add, passwd, groups)
			if (err != nil) != tc.bad {
				t.Fatalf("error = %v, bad = %v", err, tc.bad)
			}
			if !tc.bad && (got.User() != tc.want.User() || !slices.Equal(got.Groups, tc.want.Groups)) {
				t.Fatalf("identity = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestWriteHelperCarriesPrimaryAndSupplementaryGroups(t *testing.T) {
	daemon := aDaemonThatHolds(t, aTargetThatMounts(mountsOfItsOwn()))
	identity := RuntimeIdentity{UID: "1234", GID: "2345", Groups: []string{"3456", "4567"}}
	asked := daemon.askedDuring(func() {
		_, _ = CaptureSidecarAsIdentity(context.Background(), daemon.client, nameOfTheTarget, identity, []string{"true"})
	})
	if len(asked) != 1 {
		t.Fatalf("helpers = %d", len(asked))
	}
	if asked[0].User != identity.User() || !slices.Equal(asked[0].HostConfig.GroupAdd, identity.Groups) {
		t.Fatalf("helper identity = %s %v", asked[0].User, asked[0].HostConfig.GroupAdd)
	}
	if len(asked[0].HostConfig.CapAdd) != 0 || !slices.Contains(asked[0].HostConfig.CapDrop, "ALL") {
		t.Fatalf("permission helper retained capabilities: %+v", asked[0].HostConfig)
	}
	if !slices.Contains(asked[0].HostConfig.VolumesFrom, idOfTheTarget) {
		t.Fatalf("application mount modes were not preserved: %+v", asked[0].HostConfig)
	}
}
