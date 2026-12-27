package backup

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/client"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// Can the application actually WRITE to what it just got back? (#34)
//
// The restore gate is Docker health, which says the container came up. It does
// not say the application can write, and that failure does not surface until it
// tries — days later, when someone uploads a file.
//
// R4 §Issue 34 is why this has to run as the application's own uid. A check that
// ran as root "reported all five binds writable" and "would have passed even
// with completely wrong ownership — the exact failure the check exists to
// catch". Root succeeding proves nothing at all, so root is not tested: that is
// the finding, not a shortcut.
//
// A confirmed failure is returned for the caller to report as incomplete after
// starting recovered services. An unavailable check remains explicitly unproven.

// Write-test verdict tags. Only ever a destination follows.
const (
	writeOK   = "WOK"
	writeFail = "WFAIL"
	writeSkip = "WSKIP"
)

// writabilityMarker is the file the test creates and removes. The PID suffix
// and a random suffix keep two runs from colliding, and every exit path clears
// only the marker this invocation created.
const writabilityMarker = ".dockback-w"

// writabilityScript touches and removes a marker in each destination.
//
// Cleanup happens twice on purpose: inline after each attempt, and again from a
// trap that fires on EXIT, INT and TERM. The trap names only this run's current
// marker, never a wildcard that could remove another run's file.
//
// umask 077 and mktemp keep a marker private and never truncate an existing file.
func writabilityScript(dests []string) string {
	if len(dests) == 0 {
		return ""
	}
	var script strings.Builder
	script.WriteString("set --")
	for _, dest := range dests {
		script.WriteString(" '" + shellEscape(dest) + "'")
	}
	script.WriteString(`; f=""; trap '[ -z "$f" ] || rm -f "$f" 2>/dev/null' EXIT INT TERM; `)
	script.WriteString(`for d in "$@"; do `)
	script.WriteString(`[ -d "$d" ] || { printf '` + writeSkip + `|%s\n' "$d"; continue; }; `)
	script.WriteString(`if f=$(umask 077; mktemp "$d/` + writabilityMarker + `.$$.XXXXXX") 2>/dev/null && rm -f "$f" 2>/dev/null; then printf '` + writeOK + `|%s\n' "$d"; else printf '` + writeFail + `|%s\n' "$d"; fi; `)
	script.WriteString(`[ -z "$f" ] || rm -f "$f" 2>/dev/null; f=""; done`)
	return script.String()
}

// parseWritability reads the verdicts. A destination the script said nothing
// about is absent from both lists — silence is not a pass.
func parseWritability(out string) (writable, refused, absent []string) {
	for _, line := range strings.Split(out, "\n") {
		verdict, dest, ok := strings.Cut(strings.TrimSpace(line), "|")
		if !ok || dest == "" {
			continue
		}
		switch verdict {
		case writeOK:
			writable = append(writable, dest)
		case writeFail:
			refused = append(refused, dest)
		case writeSkip:
			absent = append(absent, dest)
		}
	}
	sort.Strings(writable)
	sort.Strings(refused)
	sort.Strings(absent)
	return writable, refused, absent
}

// writableDestinations are the mounts the application is expected to write to.
//
// Read-only mounts are excluded because failing to write to them is correct, and
// a file-rooted bind is a file rather than a directory to create a marker in.
func writableDestinations(man *Manifest) []string {
	if man == nil {
		return nil
	}
	var dests []string
	seen := map[string]bool{}
	for _, v := range man.Volumes {
		dest := normalizeMountDest(v.Destination)
		if dest == "" || dest == "/" || v.ReadOnly || seen[dest] {
			continue
		}
		if v.Kind == dockercli.MountKindFile || v.Archive != "" {
			continue
		}
		seen[dest] = true
		dests = append(dests, dest)
	}
	sort.Strings(dests)
	return dests
}

// hostSourceFor is the host path behind a destination, so a fix can name the
// path the operator would actually type.
func hostSourceFor(man *Manifest, dest string) string {
	if man == nil {
		return ""
	}
	want := normalizeMountDest(dest)
	for _, v := range man.MountedBinds {
		if normalizeMountDest(v.Destination) == want {
			return v.Source
		}
	}
	for _, v := range man.Volumes {
		if v.Type == "bind" && normalizeMountDest(v.Destination) == want {
			return v.Source
		}
	}
	return ""
}

func writableOnDestination(man *Manifest, target types.ContainerJSON) []string {
	if man == nil {
		return nil
	}
	copy := *man
	copy.Volumes = append([]VolumeRef(nil), man.Volumes...)
	for i, v := range copy.Volumes {
		for _, m := range target.Mounts {
			if normalizeMountDest(m.Destination) == normalizeMountDest(v.Destination) {
				copy.Volumes[i].ReadOnly = !m.RW
				break
			}
		}
	}
	return writableDestinations(&copy)
}

// verifyWritable tests that the application's own uid can write where it must.
//
// It returns confirmed access failures without rolling back recovered data.
func (e *Engine) verifyWritable(ctx context.Context, cli *client.Client, b *store.Backup, man *Manifest, opts RestoreOptions) error {
	if man == nil || !opts.Volumes || opts.AsName != "" {
		return nil
	}
	identity, target, source, err := e.destinationIdentity(ctx, cli, b, opts)
	if err != nil {
		// Never a guess. Testing as root would pass whatever the ownership is,
		// which is the failure this exists to catch rather than a fallback.
		e.logf(b.ID, "INFO", "Writability not tested — the destination runtime uid and groups could not be established (%v)", err)
		return nil
	}
	if identity.UID == "0" {
		e.logf(b.ID, "INFO", "Writability not tested — %s root, and root can write anywhere, so the test would pass whatever the ownership is", source)
		return nil
	}

	dests := writableOnDestination(man, target)
	if len(dests) == 0 {
		return nil
	}
	out, err := dockercli.CaptureSidecarAsIdentity(ctx, cli, opts.TargetID, identity, []string{"/bin/sh", "-c", writabilityScript(dests)})
	if err != nil {
		e.logf(b.ID, "INFO", "Could not test whether %s can write to its restored data (%v) — the data is restored, but it was not confirmed writable", b.TargetName, err)
		return nil
	}
	writable, refused, absent := parseWritability(string(out))
	verdicts := map[string]bool{}
	for _, set := range [][]string{writable, refused, absent} {
		for _, dest := range set {
			verdicts[dest] = true
		}
	}
	for _, dest := range dests {
		if !verdicts[dest] {
			absent = append(absent, dest)
		}
	}

	if len(absent) > 0 {
		e.logf(b.ID, "INFO", "%d recorded %s not present on the target to test: %s",
			len(absent), plural(len(absent), "mount is", "mounts are"), namedTables(absent))
	}
	if len(refused) == 0 {
		if len(writable) > 0 {
			e.logf(b.ID, "INFO", "Write check passed as %s, supplementary groups %v (%s): created and removed a file in %d restored mount root(s); nested-file access was not tested",
				identity.User(), identity.Groups, source, len(writable))
		}
		return nil
	}

	e.logf(b.ID, "WARN", "%s could not create a file in %d restored mount root(s) as %s, supplementary groups %v (%s). Review destination ownership, modes, ACLs and mount settings:",
		b.TargetName, len(refused), identity.User(), identity.Groups, source)
	for _, dest := range refused {
		if host := liveHostPath(target, dest); host != "" {
			e.logf(b.ID, "WARN", "  %s — destination host path: %s", dest, host)
			continue
		}
		e.logf(b.ID, "WARN", "  %s — inspect this mount inside the destination container", dest)
	}
	if source == pinnedUserSource {
		e.logf(b.ID, "INFO", "This check used the pinned data owner; the destination's application user is undeclared, so its runtime access remains unconfirmed")
		return nil
	}
	return fmt.Errorf("%s could not create and remove a file in its restored mount roots as %s: %s", b.TargetName, identity.User(), strings.Join(refused, ", "))
}
