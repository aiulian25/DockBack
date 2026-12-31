package backup

import (
	"testing"

	"dockback/internal/dockercli"
)

// WEB-10, the rule by itself: which restores write only what is missing.
func TestWhichStackRestoresKeepExistingProjectFiles(t *testing.T) {
	cases := []struct {
		what    string
		options StackRestoreOptions
		policy  dockercli.HostWritePolicy
	}{
		{"the whole stack", StackRestoreOptions{ReconstructHost: true}, dockercli.ReplaceExisting},
		{"the whole stack, an empty selection", StackRestoreOptions{ReconstructHost: true, Services: []string{}}, dockercli.ReplaceExisting},
		{"some services selected", StackRestoreOptions{ReconstructHost: true, Services: []string{"db"}}, dockercli.KeepExisting},
		{"a member with no backup", StackRestoreOptions{ReconstructHost: true, MissingMembers: []string{"db"}}, dockercli.KeepExisting},
		{"files only", StackRestoreOptions{FilesOnly: true}, dockercli.KeepExisting},
	}
	for _, c := range cases {
		if got := hostWritePolicy(c.options.keepsExistingProjectFiles()); got != c.policy {
			t.Errorf("%s: policy %d, not %d", c.what, got, c.policy)
		}
	}
}
