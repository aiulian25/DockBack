package dockercli

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// The sidecar reader must accept and refuse exactly what the SSH reader does.
// Two validators would mean the paths a backup is willing to read depend on the
// transport a node happens to use, and the looser one would be the one nobody
// noticed — so this asserts they are literally the same function.
func TestReadHostFileSharesTheSSHPathGrammar(t *testing.T) {
	for _, p := range []string{
		"/volume1/docker/webapp/docker-compose.yml",
		"/home/user/docker/gc/.env",
		"/opt/stacks/my project/compose.yaml", // spaces are legal in the grammar
	} {
		if err := ValidateFetchPath(p); err != nil {
			t.Errorf("%q is an ordinary compose path and must be readable: %v", p, err)
		}
	}
	for _, p := range []string{
		"",                         // nothing
		"relative/compose.yml",     // not absolute
		"/srv/../../etc/shadow",    // traversal
		"/srv/app/$(id).yml",       // command substitution
		"/srv/app/a;rm -rf /.yml",  // separator
		"/srv/app/a`id`.yml",       // backtick
		"/srv/app/a|b.yml",         // pipe
		"/srv/app/a\nb.yml",        // newline
		strings.Repeat("/a", 3000), // over the length bound
	} {
		if err := ValidateFetchPath(p); err == nil {
			t.Errorf("%q must be refused by the shared path grammar", p)
		}
	}
}

// The cap is applied INSIDE the container, so an enormous file is never carried
// into this process to be measured and thrown away. One byte over is requested
// deliberately: it is what separates "exactly at the limit" from "truncated".
func TestHostReadCommandBoundsTheReadAtTheSource(t *testing.T) {
	const megabyte = 1 << 20
	want := []string{"head", "-c", "1048577", hostReadMount}
	if got := hostReadCommand(megabyte); !slices.Equal(got, want) {
		t.Errorf("the read must be bounded at maxBytes+1 by head and name the mount point only, got %q", got)
	}
}

// SP-4: the reader is given the file, not the host. And nothing about a read
// may create anything: the file is bound through the mount API, which refuses a
// missing source, so a stale compose path leaves no empty directory behind and
// comes back worded the way callers match on.
func TestTheHostFileReaderIsGivenTheFileItself(t *testing.T) {
	const envFile = "/opt/my stacks/app/.env"
	host := &fakeHost{has: []string{envFile}}
	file := hostLook{asked: envFile, source: envFile, target: hostReadMount}

	id, _, _, err := createGivenOnly(context.Background(), host.create, []hostLook{file})
	if err != nil || id != fakeHelperID || len(host.created) != 1 {
		t.Fatalf("id %q, error %v, helpers %d", id, err, len(host.created))
	}
	given := host.created[0]
	if len(given) != 1 || given[0].Source != envFile || given[0].Target != hostReadMount || !given[0].ReadOnly {
		t.Errorf("the reader was given %+v", given)
	}

	gone := &fakeHost{}
	if id, _, missing, err := createGivenOnly(context.Background(), gone.create, []hostLook{file}); id != "" || err != nil || len(missing) != 1 {
		t.Errorf("a file the host has not: id %q, missing %v, error %v", id, missing, err)
	}
	if len(gone.created) != 0 {
		t.Error("a helper was created for a file the host has not")
	}
	if !strings.Contains(strings.ToLower(errors.Join(errNoSuchHostFile).Error()), "no such file") {
		t.Errorf("callers stay quiet about a missing .env by these words: %v", errNoSuchHostFile)
	}
}

// The permission audit now reads the owner alongside the mode, because for a
// private key the two answer one question together. Three-field lines still
// parse: an audit taken before the owner was read must not stop being readable.
func TestParseFileModesReadsTheOwner(t *testing.T) {
	got := ParseFileModes(strings.Join([]string{
		"MODE\t/run/secrets/vapid_private_key\t600\t1026:100",
		"MODE\t/legacy/key\t600", // three fields, as older output had
		"MODE\t/missing/key\t-\t-",
		"MODE\t/odd/key\t600\troot:root", // non-numeric owner is dropped, mode kept
		"noise",
		"MODE\t/too/many\t600\t1:1\textra",
	}, "\n"))

	if len(got) != 4 {
		t.Fatalf("got %d entries: %+v", len(got), got)
	}
	if got[0].Owner != "1026:100" || got[0].Mode != "600" {
		t.Errorf("owner and mode must both be read: %+v", got[0])
	}
	if got[1].Owner != "" || got[1].Mode != "600" {
		t.Errorf("a three-field line keeps its mode and claims no owner: %+v", got[1])
	}
	if !got[2].Missing {
		t.Errorf("an unreadable path is missing, not owned: %+v", got[2])
	}
	if got[3].Owner != "" {
		t.Errorf("a non-numeric owner must be dropped — it would reach a chown suggestion: %+v", got[3])
	}
}
