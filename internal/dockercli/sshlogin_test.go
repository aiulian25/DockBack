package dockercli

import "testing"

func TestProcessOwnerReadsTheRealIds(t *testing.T) {
	cases := map[string]string{
		"Name:\tcat\nUid:\t1001\t1001\t1001\t1001\nGid:\t1002\t1002\t1002\t1002\n": "1001:1002",
		"Uid:\t0\t0\t0\t0\nGid:\t0\t0\t0\t0\n":                                     "",
		"Uid:\t1001\t1001\n":                                                       "",
		"":                                                                         "",
	}
	for status, want := range cases {
		if got := processOwner(status); got != want {
			t.Errorf("processOwner(%q) = %q, want %q", status, got, want)
		}
	}
}

func TestTheProcessStatusPathIsOneAnSSHReadAccepts(t *testing.T) {
	if err := validateFetchPath(processStatusPath); err != nil {
		t.Errorf("the path is refused: %v", err)
	}
}
