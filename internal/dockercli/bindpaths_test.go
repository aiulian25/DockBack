package dockercli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
)

// The preflight only gets to warn about paths it can see, so the reader has to
// find every host bind in BOTH places the daemon records them, and none of the
// things that merely look like one.
func TestContainerBindMounts(t *testing.T) {
	insp := types.ContainerJSON{
		ContainerJSONBase: &types.ContainerJSONBase{
			HostConfig: &container.HostConfig{
				Binds: []string{
					"/volume1/docker/app/data:/app/data",              // 2-part
					"/volume1/docker/app/secrets/key:/run/secrets:ro", // 3-part: options dropped
					"appvol:/var/lib/app",                             // named volume: not a host path
					"malformed-no-colon",
				},
			},
		},
		Mounts: []types.MountPoint{
			{Type: "bind", Source: "/volume1/docker/app/logs", Destination: "/app/logs"},
			{Type: "volume", Source: "/var/lib/docker/volumes/x/_data", Destination: "/x", Name: "x"},
			{Type: "bind", Source: "/volume1/docker/app/data", Destination: "/app/data"}, // dup of a Binds entry
		},
	}
	raw, err := json.Marshal(&insp)
	if err != nil {
		t.Fatal(err)
	}
	got := ContainerBindMounts(raw)

	want := []BindMount{
		{Source: "/volume1/docker/app/data", Destination: "/app/data"},
		{Source: "/volume1/docker/app/logs", Destination: "/app/logs"},
		{Source: "/volume1/docker/app/secrets/key", Destination: "/run/secrets"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d binds %v, want %d", len(got), got, len(want))
	}
	// Sorted by source, so the report an operator reads is stable run to run.
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("bind %d: got %+v, want %+v", i, got[i], want[i])
		}
	}
}

// Unparseable JSON must yield no binds rather than a panic — a restore is never
// blocked by the preflight failing to read something.
func TestContainerBindMountsRejectsGarbage(t *testing.T) {
	if got := ContainerBindMounts([]byte("not json")); got != nil {
		t.Errorf("garbage inspect JSON should produce no binds, got %v", got)
	}
}

// A missing directory is bound itself, and a missing file by way of the folder
// it belongs in: a mistake in path construction can then reach nothing beside
// what is being created. The folder that held both used to be bound whole.
func TestHostEnsureBindsGiveADirectoryItselfAndAFileItsFolder(t *testing.T) {
	binds := hostEnsureBinds([]HostPathSpec{
		{Path: "/home/user/docker/gc/volumes/uploads", Kind: MountKindDir},
		{Path: "/home/user/docker/gc/volumes/pgdata", Kind: MountKindDir, Owner: "101:104", Mode: "700"},
		{Path: "/home/user/docker/gc/secrets/vapid_private_key", Kind: MountKindFile, Owner: "1026:100", Mode: "600"},
		{Path: "/home/user/docker/gc/secrets/vapid_public_key", Kind: MountKindFile},
		// Refused: a system location, too shallow, unknown kind, bind-spec injection.
		{Path: "/etc/ssl/private/app.key", Kind: MountKindFile},
		{Path: "/key.pem", Kind: MountKindFile},
		{Path: "/srv/app/data", Kind: ""},
		{Path: "/srv/app:/etc/x", Kind: MountKindDir},
	})

	given := map[string]hostEnsureBind{}
	for _, bind := range binds {
		given[bind.source] = bind
	}
	if len(binds) != 3 || len(given) != 3 {
		t.Fatalf("two directories and one folder of files, got %d: %+v", len(binds), binds)
	}
	for _, directory := range []string{"/home/user/docker/gc/volumes/uploads", "/home/user/docker/gc/volumes/pgdata"} {
		if bind, bound := given[directory]; !bound || bind.directory == nil || len(bind.files) != 0 {
			t.Errorf("%s must be bound by itself, got %+v", directory, bind)
		}
	}
	if _, bound := given["/home/user/docker/gc/volumes"]; bound {
		t.Error("the folder that holds the directories must not be bound: it holds whatever else is beside them")
	}
	if secrets := given["/home/user/docker/gc/secrets"]; secrets.directory != nil || len(secrets.files) != 2 {
		t.Errorf("the files' folder must be bound once for both, got %+v", secrets)
	}
	for _, refused := range []string{"/etc/ssl/private", "/", "/srv/app", "/srv/app/data"} {
		if _, bound := given[refused]; bound {
			t.Errorf("%q must never be bound read-write", refused)
		}
	}
}

// The script is the only thing that runs as root against a host filesystem, so
// what it does to each kind — and how it quotes — is pinned.
func TestHostEnsureScript(t *testing.T) {
	script := hostEnsureScript(hostEnsureBinds([]HostPathSpec{
		{Path: "/srv/app/data", Kind: MountKindDir, Owner: "101:104", Mode: "700"},
		{Path: "/srv/app/plain", Kind: MountKindDir},
		{Path: "/srv/secrets/key", Kind: MountKindFile, Owner: "1026:100", Mode: "600"},
	}))

	// A directory is the bind's own source, which the daemon makes: no command
	// creates it. A file is created only if absent, and never truncated — one
	// that turned up since the probe is the real one.
	if strings.Contains(script, "mkdir") {
		t.Errorf("the helper must create no directory itself, got: %s", script)
	}
	if !strings.Contains(script, "[ -e '/dockback-ensure2/key' ] || (umask 077; : > '/dockback-ensure2/key')") {
		t.Errorf("a file placeholder must be guarded and private, got: %s", script)
	}
	// Recorded ownership is applied; unrecorded is left alone rather than guessed.
	for _, want := range []string{
		"chown 101:104 '/dockback-ensure0'",
		"chmod 700 '/dockback-ensure0'",
		"chown 1026:100 '/dockback-ensure2/key'",
		"chmod 600 '/dockback-ensure2/key'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script must contain %q\ngot: %s", want, script)
		}
	}
	if strings.Contains(script, "/dockback-ensure1") {
		t.Errorf("a directory with no recorded owner or mode needs no command, got: %s", script)
	}
	if strings.Contains(script, "chown  ") || strings.Contains(script, "chmod  ") {
		t.Errorf("an unrecorded owner or mode must produce no command at all, got: %s", script)
	}
	// One failure must not take the rest of the paths down with it.
	if strings.Contains(script, "set -e") {
		t.Error("the script must not abort on the first path that cannot be created")
	}
}

// A malformed owner or mode must never reach a chown/chmod — they are the only
// values in the script that do not go through shQuote.
func TestHostEnsureScriptRejectsMalformedOwnerAndMode(t *testing.T) {
	binds := hostEnsureBinds([]HostPathSpec{
		{Path: "/srv/app/data", Kind: MountKindDir, Owner: "root:root; rm -rf /", Mode: "7ç0"},
		{Path: "/srv/app/other", Kind: MountKindDir, Owner: "$(id -u)", Mode: "999999"},
	})
	script := hostEnsureScript(binds)
	for _, bad := range []string{"rm -rf", "root:root", "$(id -u)", "7ç0", "999999"} {
		if strings.Contains(script, bad) {
			t.Errorf("%q must never reach the script, got: %s", bad, script)
		}
	}
	if len(binds) != 2 || binds[0].source != "/srv/app/data" {
		t.Errorf("the directory itself must still be created when only its metadata is unusable, got %+v", binds)
	}
}

// The leaf DockBack creates comes from an allow-list grammar, so a name outside
// it is refused rather than escaped around. That ordering is the point: quoting
// makes a hostile name safe to pass, whereas refusing means it is never created
// at all — and a path this cannot describe is one the operator should be told
// about, not one it invents a close approximation of.
func TestHostEnsureBindsRefuseUnsafeLeafNames(t *testing.T) {
	for _, p := range []string{
		"/srv/app/it's",    // quote
		"/srv/app/a b",     // space
		"/srv/app/-rf",     // leading dash reads as a flag
		"/srv/app/.hidden", // leading dot is outside the grammar
	} {
		for _, kind := range []string{MountKindDir, MountKindFile} {
			if binds := hostEnsureBinds([]HostPathSpec{{Path: p, Kind: kind}}); len(binds) != 0 {
				t.Errorf("%q must be refused as a %s, not created; got %+v", p, kind, binds)
			}
		}
	}

	// A space in a folder ABOVE the leaf is fine and must still work: the source
	// travels as one element of the bind list, which is never shell-split, and
	// the leaf is an ordinary name.
	binds := hostEnsureBinds([]HostPathSpec{{Path: "/srv/my data/uploads", Kind: MountKindDir, Mode: "750"}})
	if len(binds) != 1 || binds[0].source != "/srv/my data/uploads" {
		t.Fatalf("a directory under a folder containing a space must still be bound, got %+v", binds)
	}
	if got := hostEnsureScript(binds); got != "chmod 750 '/dockback-ensure0'; " {
		t.Errorf("its mode must be set on the mount, and no host path reaches the shell; got: %s", got)
	}
}
