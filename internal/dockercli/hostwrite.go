package dockercli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
)

// hostReconstructMount is the fixed in-sidecar mountpoint of what a host write
// is given: the stack directory itself for a reconstruction and for a project
// folder's files, and the folder a single file belongs in for WriteHostFile.
//
// The stack directory's PARENT used to be bound, so the sidecar could read that
// folder's owner and stamp the new stack directory to match. It could then
// write to every other stack beside the one it was rebuilding (SP-4). The
// directory keeps its own owner now, and one the daemon had to make gets the
// owner the restore is made for.
const hostReconstructMount = "/dockback-host"

// standardComposeNames are the filenames Docker Compose looks for, in the order
// it looks for them. The FIRST one present in a directory is the file
// `docker compose` will actually use, which is what makes the order matter here:
// writing docker-compose.yml into a folder that already has compose.yaml
// produces a file nothing reads.
var standardComposeNames = []string{
	"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml",
}

// IsDefaultComposeName reports whether `docker compose` reads a file of this
// name on its own, with no -f.
func IsDefaultComposeName(name string) bool {
	return slices.Contains(standardComposeNames, name)
}

// displacedSuffix marks the copy of an existing compose file that a
// reconstruction replaced (F176).
//
// This used to be handled the other way round: the reconstruction was written
// beside the existing file as docker-compose.dockback-restored.yml, on the rule
// that DockBack never overwrites a hand-edited compose. The rule was right and
// the outcome was not. It leaves two compose files in one directory where the
// canonical name — the one `docker compose` reads, the one every command and
// every set of instructions assumes — is the stale one, and the accurate file is
// the one with the odd name that has to be passed with -f every time.
//
// So the reconstruction now takes the canonical name and the existing file is
// RENAMED aside, timestamped. Nothing is destroyed, which was the point of the
// original rule; what changes is which of the two a bare `docker compose up`
// picks, and it is now the one that matches what is actually running.
const displacedSuffix = ".pre-dockback-restore"

// composeTimestamp formats the moment a file was displaced, for its new name.
// Sortable, no spaces or colons, safe as a path component.
func composeTimestamp(t time.Time) string {
	return t.UTC().Format("20060102-150405")
}

// safeHostComponent is the grammar for a single path component (a stack folder
// name or a compose filename) that we are willing to embed in a shell command or
// a bind spec. Anything outside it is rejected rather than escaped, so a crafted
// compose label can never inject a mount option, a second bind, or a shell token.
var safeHostComponent = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ownerRe validates the "uid:gid" read back from stat before it is embedded in a
// chown command — numeric only, no shell metacharacters.
var ownerRe = regexp.MustCompile(`^[0-9]+:[0-9]+$`)

// modeRe validates the octal permission bits read back from stat before they are
// recorded or embedded in a chmod — the same rule as ownerRe, for the same
// reason. Three or four digits covers the ordinary bits and the setuid/sticky
// forms; anything else is not a mode we are willing to reproduce.
var modeRe = regexp.MustCompile(`^[0-7]{3,4}$`)

// forbiddenHostRoots are absolute paths DockBack refuses to reconstruct a stack
// into — system locations where writing a directory + compose file would be
// dangerous or nonsensical. The check matches the path itself or anything under
// it, so e.g. /etc, /etc/anything, /var/lib/docker/... are all refused.
var forbiddenHostRoots = []string{
	"/", "/bin", "/boot", "/dev", "/etc", "/lib", "/lib32", "/lib64",
	"/proc", "/root", "/run", "/sbin", "/sys", "/usr", "/var/lib",
	"/var/run",
}

// ForbiddenHostRoot reports whether p is (or lives under) a system root
// DockBack refuses to write into — the single source of truth shared by
// write-time validation (validateHostStackDir) and API-side validation of a
// path-remap target base (F81), so the two can never drift.
func ForbiddenHostRoot(p string) bool {
	clean := path.Clean(strings.TrimSpace(p))
	if clean == "/" || clean == "." {
		return true
	}
	for _, bad := range forbiddenHostRoots {
		if bad == "/" {
			continue
		}
		if clean == bad || strings.HasPrefix(clean+"/", bad+"/") {
			return true
		}
	}
	return false
}

// asideSuffix marks a captured original compose file that is deliberately NOT
// the one `docker compose` reads (F57). That is only the case when the backup
// holds no original under the stack's own compose name, so the reconstruction
// has to take that name and the captured files can only sit beside it.
const asideSuffix = ".original-from-backup"

// NamedFile is one file to place beside the compose file, under exactly Name.
type NamedFile struct {
	Name    string
	Content []byte
}

// AsideName renders the non-canonical name a captured original is written under,
// or "" when the basename is not one we are willing to put on a host.
//
// Reuses safeComposeName's grammar so a crafted archive entry can never reach
// the shell or escape the directory: anything outside the safe-component
// alphabet collapses to the default, and the suffix is appended after that.
// Pure, so the rule is unit-testable.
func AsideName(base string) string {
	b := strings.TrimSpace(base)
	if b == "" || b == "." || b == ".." || !safeHostComponent.MatchString(b) {
		return ""
	}
	return b + asideSuffix
}

// HostReconstructResult reports what a successful stack-directory reconstruction
// wrote, so the caller can log it precisely for the user.
type HostReconstructResult struct {
	Path       string // absolute host path of the compose file that was written
	Dir        string // absolute host stack directory that now holds it
	CreatedDir bool   // absent before this reconstruction; existing directory modes must be preserved
	// EnvPath is where the .env was written, when the caller supplied one and
	// it needed writing (F194). Empty otherwise.
	EnvPath string
	// EnvDisplaced is where a previous .env was renamed to, empty when there was
	// none or it already matched.
	EnvDisplaced string
	// Displaced is the absolute path the previous compose file was renamed to,
	// empty when there was nothing there or when it already matched (F176).
	Displaced string
	// Beside are the absolute paths of the files written next to the compose
	// file under their own names, and BesideDisplaced where the different files
	// that held those names were renamed to.
	Beside          []string
	BesideDisplaced []string
	// Unchanged is true when a compose file was already present and byte-identical
	// to the reconstruction, so nothing was written or renamed. Re-running a
	// restore has to converge, not accumulate a .bak per attempt.
	Unchanged bool
	Owner     string // uid:gid stamped on the dir and the files written (the dir's own, or the one the restore is made for), "" if unknown
	// Kept are the files a KeepExisting write found already there and left
	// exactly as they were.
	Kept []string
	// PlainComposeReads is the compose file a `docker compose` with no -f reads
	// in this folder when that is not Path: the folder holds more than one
	// compose file, and the one this stack runs from is not the one Compose picks
	// by default. Empty when there is no such ambiguity.
	PlainComposeReads string
	// Failed names each file that could not be written, with the reason.
	Failed []string
}

// HostWritePolicy is what a stack-folder write does with a file already at a
// name it is about to write.
type HostWritePolicy int

const (
	// ReplaceExisting renames a different file aside and writes in its place: a
	// full restore puts back what the stack ran from.
	ReplaceExisting HostWritePolicy = iota
	// KeepExisting leaves every file that is there as it is and writes only the
	// missing ones: a files-only restore promises that nothing existing changes.
	KeepExisting
)

const envFileName = ".env"

// errHostFileTaken is a write refused because something already holds the name.
var errHostFileTaken = errors.New("something is already there")

// validateHostStackDir vets an absolute host directory we are about to create and
// write a compose file into, returning the parent to bind-mount and the leaf
// component to create under it. It is deliberately strict — this is the one place
// DockBack writes to arbitrary host paths, so the rules are allow-list shaped:
//
//   - must be a clean, absolute path with no bind/shell-hostile characters,
//   - at least two components deep (never a top-level dir like /app),
//   - not a system root (see forbiddenHostRoots), and
//   - the leaf name must match the safe component grammar.
//
// Split out as a pure function so the security rules are unit-tested without a
// live daemon.
func validateHostStackDir(dir string) (parent, base string, err error) {
	return validateHostPath(dir, "stack directory")
}

// validateHostPath is those rules, shared by every host write.
//
// One implementation on purpose. There are now two things DockBack puts on a
// host filesystem — a stack directory with its compose file, and a bind mount
// whose root is a single file — and they need identical guarantees. Two copies
// of a security check drift, and the copy that drifts is the one nobody
// remembered to update.
//
// `what` names the thing in the error only; the rules never vary by caller.
func validateHostPath(p, what string) (parent, base string, err error) {
	d := strings.TrimSpace(p)
	if d == "" {
		return "", "", fmt.Errorf("empty %s", what)
	}
	// ':' would break the "src:dst" bind spec; NUL/newline are shell-hostile.
	if strings.ContainsAny(d, ":\n\r\x00") {
		return "", "", fmt.Errorf("%s %q contains an unsafe character", what, p)
	}
	if !path.IsAbs(d) {
		return "", "", fmt.Errorf("%s %q must be an absolute path", what, p)
	}
	clean := path.Clean(d)
	parts := strings.Split(strings.Trim(clean, "/"), "/")
	if len(parts) < 2 {
		return "", "", fmt.Errorf("refusing to write to the top-level path %q — too shallow to be a %s", clean, what)
	}
	// Depth guard above already rejected "/" — the shared helper handles the rest.
	// For a file this also rules out its PARENT being a system directory, because
	// the parent is what gets bound read-write to do the write.
	if ForbiddenHostRoot(clean) {
		return "", "", fmt.Errorf("refusing to write into the system path %q", clean)
	}
	base = path.Base(clean)
	if base == "." || base == ".." || !safeHostComponent.MatchString(base) {
		return "", "", fmt.Errorf("unsafe %s name %q", what, base)
	}
	return path.Dir(clean), base, nil
}

// ValidHostTarget reports whether DockBack is willing to create or write p on a
// host, returning the reason when it is not.
//
// The exported face of validateHostPath, so a caller deciding what it can do
// about a missing path asks the SAME question the write itself will ask. Without
// it a planner would have its own idea of what is safe, and the two would answer
// differently the day one of them changed — which for a check whose whole job is
// keeping writes out of system locations is the failure that matters.
func ValidHostTarget(p string) error {
	_, _, err := validateHostPath(p, "bind mount source")
	return err
}

// hostFileTempSuffix names the staging file a host write goes through. A restore
// interrupted mid-stream must leave the previous file intact rather than a
// truncated one, so the bytes land beside the target and are renamed over it.
const hostFileTempSuffix = ".dockback-partial"

// WriteHostFile writes one file onto a node's host filesystem, with a given
// owner and mode, through a short-lived root sidecar (F81).
//
// It exists for the bind mounts whose root is a FILE. Those cannot be restored
// the way every other mount is: the volume archive is extracted in a sidecar
// where each bind is a live mount, and replacing a bind-mounted file means
// unlinking it, which the kernel refuses with EBUSY — taking the whole restore
// down with it. So a file bind's contents travel outside that archive and are
// written here, to the host, BEFORE the container that mounts them exists.
//
// Safety of the write itself:
//
//   - the path goes through validateHostPath, so it is absolute, deep enough,
//     not a system location, and its leaf is an ordinary filename;
//   - only the file's PARENT is bound, so the sidecar can reach nothing else.
//     That folder is the least this can be given: a file is replaced by a
//     rename, and a rename is done in the folder the file is in;
//   - the bytes land in a staging file created under umask 077 and are renamed
//     into place, so an interrupted restore never leaves a truncated secret and
//     the content is never briefly world-readable;
//   - owner and mode are validated as numeric uid:gid and octal bits before they
//     reach the command, and both are passed as argv.
//
// An unreadable mode is NOT guessed. The staging file's 0600 stands instead,
// because for the files this feature exists to carry — keys, licences, tokens —
// too tight is recoverable and too loose is not.
func WriteHostFile(ctx context.Context, c *client.Client, hostPath string, content []byte, owner, mode string) error {
	parent, base, err := validateHostPath(hostPath, "host file")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	if err := ensureSidecar(ctx, c); err != nil {
		return err
	}
	// Bind the PARENT read-write and nothing else. Docker creates it (mkdir -p)
	// when it is missing, which on a fresh host it usually is.
	created, err := createHelper(ctx, c,
		&container.Config{Image: sidecarRef(), Cmd: []string{"sleep", "180"}, Labels: sidecarLabels()},
		confineHelper(&container.HostConfig{Binds: []string{parent + ":" + hostReconstructMount}}))
	if err != nil {
		return fmt.Errorf("host-file sidecar create: %w", err)
	}
	defer removeContainer(c, created.ID)
	if err := c.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		return fmt.Errorf("host-file sidecar start: %w", err)
	}

	target := hostReconstructMount + "/" + base
	staging := target + hostFileTempSuffix
	if err := ExecStdin(ctx, c, created.ID, []string{"sh", "-c",
		"umask 077; cat > " + shQuote(staging)}, bytes.NewReader(content)); err != nil {
		return fmt.Errorf("writing %s: %w", hostPath, err)
	}

	// Ownership and permissions before the rename, so the file is never visible
	// at the real path under the wrong ones.
	if ownerRe.MatchString(owner) {
		if _, cerr := ExecCapture(ctx, c, created.ID, []string{"chown", owner, staging}); cerr != nil {
			return fmt.Errorf("setting ownership %s on %s: %w", owner, hostPath, cerr)
		}
	}
	if modeRe.MatchString(mode) {
		if _, cerr := ExecCapture(ctx, c, created.ID, []string{"chmod", mode, staging}); cerr != nil {
			return fmt.Errorf("setting mode %s on %s: %w", mode, hostPath, cerr)
		}
	}
	// When the source of a file bind goes missing, Docker recreates it as an
	// empty DIRECTORY the next time the container starts — and `mv` would then
	// drop the file inside it instead of replacing it. An empty directory there is
	// that artefact and nothing else, so it is removed; a directory with anything
	// in it is someone's data and is refused instead.
	place := "if [ -d " + shQuote(target) + " ]; then rmdir " + shQuote(target) +
		" || { echo 'a non-empty directory is in the way' >&2; exit 3; }; fi; mv -f " + shQuote(staging) + " " + shQuote(target)
	if _, merr := ExecCapture(ctx, c, created.ID, []string{"sh", "-c", place}); merr != nil {
		_, _ = ExecCapture(ctx, c, created.ID, []string{"rm", "-f", staging})
		return fmt.Errorf("putting %s into place: %w", hostPath, merr)
	}
	return nil
}

// safeComposeName returns a compose filename we are willing to write, defaulting
// to docker-compose.yml when the recorded name is empty or fails the safe-component
// grammar. Keeps a crafted config_files label from ever reaching the shell.
func safeComposeName(name string) string {
	n := strings.TrimSpace(name)
	if n == "" || n == "." || n == ".." || !safeHostComponent.MatchString(n) {
		return "docker-compose.yml"
	}
	return n
}

// ProjectDirMissing records only confirmed absence before a restore can create
// the directory implicitly through one of its bind mounts. An unreadable probe
// is never permission to replace an existing destination directory's mode.
func ProjectDirMissing(ctx context.Context, c *client.Client, dir string) (bool, error) {
	parent, base, err := validateHostStackDir(dir)
	if err != nil {
		return false, err
	}
	hostDir := path.Join(parent, base)
	kinds, err := ProbeHostPaths(ctx, c, []string{hostDir})
	if err != nil {
		return false, fmt.Errorf("checking project directory %s: %w", hostDir, err)
	}
	switch kinds[hostDir] {
	case HostPathMissing:
		return true, nil
	case HostPathDir:
		return false, nil
	default:
		return false, fmt.Errorf("project path %s is not a confirmed directory", hostDir)
	}
}

// ReconstructStackDirWithEnv recreates the on-host compose project directory and
// writes the compose file into it, through a short-lived sidecar that bind-mounts
// that directory and nothing else (Docker creates it when it is missing), plus an
// optional .env written beside the compose file (F194).
//
// The compose file goes under the name the stack was deployed from, a name of
// its own included: one already there and identical is left alone, a different
// one is renamed aside (or kept, under KeepExisting), and it is never
// overwritten in place.
//
// The .env gets the same rules the compose file earned: never destroyed (an
// existing different one is renamed aside, timestamped), never rewritten when
// identical (a re-run converges), and mode 0600 — it exists precisely because
// it holds the secrets the compose file no longer does, so it is readable by
// its owner and nobody else.
// preferOwner (F230) is the "uid:gid" the restore is being performed FOR, used
// only when the directory reads as root — which is what one Docker created a
// moment ago always reads as. Empty leaves such a directory root's.
//
// An empty compose writes no file under the canonical name: only the folder,
// the .env and the beside files.
//
// beside are written next to the compose file under their own names, by the
// same rules as the compose file: identical is left alone, different is renamed
// aside first. The caller decides the names — an original compose file under
// its own name, DockBack's reconstruction under one Compose does not read.
//
// policy KeepExisting changes "renamed aside" to "left as it is" for every one
// of these files, and lists them in Kept. Under either policy a file is created
// only where nothing is, and a beside file that cannot be written is named in
// Failed rather than skipped in silence.
func ReconstructStackDirWithEnv(ctx context.Context, c *client.Client, stackDir, composeName string, compose, envFile []byte, preferOwner string, policy HostWritePolicy, beside ...NamedFile) (result *HostReconstructResult, resultErr error) {
	parent, base, err := validateHostStackDir(stackDir)
	if err != nil {
		return nil, err
	}
	hostDir := path.Join(parent, base)
	cname := safeComposeName(composeName)

	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	if err := ensureSidecar(ctx, c); err != nil {
		return nil, err
	}
	createdDir, err := ProjectDirMissing(ctx, c, hostDir)
	if err != nil {
		return nil, err
	}
	// Bind the stack directory itself read-write, and nothing beside it. Docker
	// creates it (mkdir -p) if missing. The path was validated above and
	// contains no ':' so the bind spec is unambiguous.
	created, err := createHelper(ctx, c,
		&container.Config{Image: sidecarRef(), Cmd: []string{"sleep", "180"}, Labels: sidecarLabels()},
		confineHelper(&container.HostConfig{Binds: []string{hostDir + ":" + hostReconstructMount}}))
	if err != nil {
		return nil, fmt.Errorf("host-write sidecar create: %w", err)
	}
	defer removeContainer(c, created.ID)
	if err := c.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		return nil, fmt.Errorf("host-write sidecar start: %w", err)
	}
	defer func() {
		if result == nil {
			return
		}
		result.CreatedDir = createdDir
		var files []string
		for _, file := range append(append([]string{result.Path}, result.Beside...), result.Kept...) {
			if file != "" {
				files = append(files, hostReconstructMount+"/"+path.Base(file))
			}
		}
		if len(envFile) > 0 {
			files = append(files, hostReconstructMount+"/"+envFileName)
		}
		resultErr = errors.Join(resultErr, verifyHostProjectAccess(ctx, c, created.ID, hostReconstructMount, result.Owner, files))
	}()

	dir := hostReconstructMount
	// Read the directory's own ownership so what is written into it matches.
	owner := ""
	if out, oerr := ExecCapture(ctx, c, created.ID, []string{"sh", "-c", "stat -c '%u:%g' " + shQuote(dir) + " 2>/dev/null || true"}); oerr == nil {
		if o := strings.TrimSpace(string(out)); ownerRe.MatchString(o) {
			owner = o
		}
	}
	// F230: a directory DOCKER just made is owned by root, and leaving it so
	// hands the operator a stack folder they need sudo to touch.
	//
	// The bind above creates the directory with `mkdir -p` if it is missing — as
	// the daemon, so root:root. On a cross-host restore it usually IS missing, so
	// the whole layout came back root's: the folder, the compose file and the
	// .env.
	//
	// So when the directory reads as root and the restore knows who the data is
	// being restored FOR, it and what is written into it get that owner instead.
	// A directory that was there under an owner of its own keeps that owner.
	if preferOwner != "" && ownerRe.MatchString(preferOwner) && (owner == "" || owner == "0:0") {
		owner = preferOwner
	}
	owner, err = applyHostMetadata(ctx, c, created.ID, dir, owner, "")
	if err != nil {
		return nil, fmt.Errorf("project directory %s: %w", hostDir, err)
	}

	// Step 15: no compose file to place under the canonical name — a
	// reconstruction that failed the Compose check goes only beside it, under a
	// name Compose does not read. The folder, the .env and those files still land.
	if len(compose) == 0 {
		res := &HostReconstructResult{Dir: hostDir, Owner: owner}
		err := writeEnvBeside(ctx, c, created.ID, dir, owner, envFile, policy, res)
		writeFilesBeside(ctx, c, created.ID, dir, owner, beside, policy, res)
		return res, err
	}

	// F176: write the file `docker compose` will actually read.
	//
	// The recorded name is the one this stack was deployed from, so it wins. But
	// if the folder holds a DIFFERENT standard name and not that one, writing the
	// recorded name would leave a file nothing reads — so the existing one is the
	// target instead.
	present := existingComposeNames(ctx, c, created.ID, dir, cname)
	target, plainComposeReads := composeWriteTarget(cname, present)
	defer func() {
		if result != nil && result.Path != "" && plainComposeReads != "" {
			result.PlainComposeReads = path.Join(hostDir, plainComposeReads)
		}
	}()

	// Already correct? Then leave the compose file alone. A restore run twice
	// must converge, not leave a .bak behind on every attempt. The .env is still
	// processed below — the compose being current says nothing about whether the
	// secrets beside it are (F194).
	if present[target] && sameContent(ctx, c, created.ID, dir+"/"+target, compose) {
		res := &HostReconstructResult{
			Path:      path.Join(hostDir, target),
			Dir:       hostDir,
			Unchanged: true,
			Owner:     owner,
		}
		err := writeEnvBeside(ctx, c, created.ID, dir, owner, envFile, policy, res)
		writeFilesBeside(ctx, c, created.ID, dir, owner, beside, policy, res)
		return res, err
	}

	if policy == KeepExisting && present[target] {
		res := &HostReconstructResult{
			Path:  path.Join(hostDir, target),
			Dir:   hostDir,
			Owner: owner,
		}
		res.Kept = append(res.Kept, res.Path)
		err := writeEnvBeside(ctx, c, created.ID, dir, owner, envFile, policy, res)
		writeFilesBeside(ctx, c, created.ID, dir, owner, beside, policy, res)
		return res, err
	}

	// Rename the existing file aside rather than overwriting it. `mv -n` refuses
	// to clobber, so a name already taken leaves BOTH files intact and the write
	// below is abandoned — the old behaviour of never destroying anything is what
	// the failure path still falls back to.
	displaced := ""
	if present[target] {
		aside := target + displacedSuffix + "-" + composeTimestamp(time.Now()) + ".yml"
		if _, merr := ExecCapture(ctx, c, created.ID, []string{"sh", "-c",
			"mv -n " + shQuote(dir+"/"+target) + " " + shQuote(dir+"/"+aside)}); merr != nil {
			return nil, fmt.Errorf("moving the existing compose file aside: %w", merr)
		}
		if out, terr := ExecCapture(ctx, c, created.ID, []string{"sh", "-c",
			"[ -e " + shQuote(dir+"/"+target) + " ] && echo yes || echo no"}); terr != nil || strings.TrimSpace(string(out)) != "no" {
			return nil, fmt.Errorf("the existing compose file could not be moved aside — nothing was overwritten")
		}
		displaced = path.Join(hostDir, aside)
	}

	res := &HostReconstructResult{
		Path:      path.Join(hostDir, target),
		Dir:       hostDir,
		Displaced: displaced,
		Owner:     owner,
	}
	// Under umask 077: when this is the operator's own file it can hold
	// passwords written straight into `environment:`.
	werr := writeNewHostFile(ctx, c, created.ID, dir+"/"+target, compose)
	composeKept := policy == KeepExisting && errors.Is(werr, errHostFileTaken)
	if werr != nil && !composeKept {
		return nil, fmt.Errorf("writing compose file: %w", werr)
	}
	if composeKept {
		res.Kept = append(res.Kept, res.Path)
	}

	if !composeKept {
		if _, err := applyHostMetadata(ctx, c, created.ID, dir+"/"+target, owner, "600"); err != nil {
			return res, fmt.Errorf("compose metadata: %w", err)
		}
	}

	err = writeEnvBeside(ctx, c, created.ID, dir, owner, envFile, policy, res)
	writeFilesBeside(ctx, c, created.ID, dir, owner, beside, policy, res)
	return res, err
}

// writeEnvBeside writes the .env next to the compose file — same never-destroy
// and converge rules, tighter mode (F194). It exists precisely because it holds
// the secrets the compose file no longer does, so it is readable by its owner
// and nobody else. Under KeepExisting an .env that is there is not touched at
// all, mode included.
func writeEnvBeside(ctx context.Context, c *client.Client, sidecarID, dir, owner string, envFile []byte, policy HostWritePolicy, res *HostReconstructResult) error {
	if len(envFile) == 0 {
		return nil
	}
	envPath := dir + "/" + envFileName
	hostEnvPath := path.Join(res.Dir, envFileName)
	if policy == KeepExisting && hostPathTaken(ctx, c, sidecarID, envPath) {
		res.Kept = append(res.Kept, hostEnvPath)
		return nil
	}
	err := replaceEnvFile(ctx, c, sidecarID, dir, envFile, res)
	if policy == KeepExisting && errors.Is(err, errHostFileTaken) {
		res.Kept = append(res.Kept, hostEnvPath)
		return nil
	}
	if err != nil {
		return err
	}
	// 0600 always — even when the content already matched, the mode is part of
	// the contract this file exists under.
	_, err = applyHostMetadata(ctx, c, sidecarID, envPath, owner, "600")
	return err
}

// replaceEnvFile leaves an identical .env alone, and otherwise moves a different
// one aside and writes envFile in its place.
func replaceEnvFile(ctx context.Context, c *client.Client, sidecarID, dir string, envFile []byte, res *HostReconstructResult) error {
	envPath := dir + "/" + envFileName
	if sameContent(ctx, c, sidecarID, envPath, envFile) {
		res.EnvPath = path.Join(res.Dir, envFileName)
		return nil
	}
	if hostPathTaken(ctx, c, sidecarID, envPath) {
		aside := envFileName + displacedSuffix + "-" + composeTimestamp(time.Now())
		if _, merr := ExecCapture(ctx, c, sidecarID, []string{"sh", "-c",
			"mv -n " + shQuote(envPath) + " " + shQuote(dir+"/"+aside)}); merr != nil {
			return fmt.Errorf("moving the existing .env aside: %w", merr)
		}
		res.EnvDisplaced = path.Join(res.Dir, aside)
	}
	if err := writeNewHostFile(ctx, c, sidecarID, envPath, envFile); err != nil {
		return fmt.Errorf("writing .env: %w", err)
	}
	res.EnvPath = path.Join(res.Dir, envFileName)
	return nil
}

// What the move-aside step reports; anything else means the name is still taken
// and the file is skipped rather than overwritten.
const (
	besideMoved  = "moved"
	besideAbsent = "absent"
)

// writeFilesBeside writes each file next to the compose file under its own
// name, by the compose file's rules: identical is left alone (a re-run
// converges), different is renamed aside first (KeepExisting: left as it is)
// and never overwritten, and the bytes are born 0600, because an original
// compose file can carry passwords.
//
// A file that cannot be written does not stop the others; it is named in
// res.Failed, and the caller decides what that means for the restore.
func writeFilesBeside(ctx context.Context, c *client.Client, sidecarID, dir, owner string, files []NamedFile, policy HostWritePolicy, res *HostReconstructResult) {
	for _, f := range files {
		if f.Name == "." || f.Name == ".." || !safeHostComponent.MatchString(f.Name) || len(f.Content) == 0 {
			continue
		}
		target := dir + "/" + f.Name
		hostPath := path.Join(res.Dir, f.Name)
		if sameContent(ctx, c, sidecarID, target, f.Content) {
			res.Beside = append(res.Beside, hostPath)
			continue
		}
		if policy == KeepExisting && hostPathTaken(ctx, c, sidecarID, target) {
			res.Kept = append(res.Kept, hostPath)
			continue
		}
		if policy == ReplaceExisting && !moveBesideAside(ctx, c, sidecarID, dir, f.Name, res) {
			res.Failed = append(res.Failed, hostPath+": the file there could not be moved aside")
			continue
		}
		err := writeNewHostFile(ctx, c, sidecarID, target, f.Content)
		if policy == KeepExisting && errors.Is(err, errHostFileTaken) {
			res.Kept = append(res.Kept, hostPath)
			continue
		}
		if err != nil {
			res.Failed = append(res.Failed, hostPath+": "+err.Error())
			continue
		}
		if _, err := applyHostMetadata(ctx, c, sidecarID, target, owner, "600"); err != nil {
			res.Failed = append(res.Failed, hostPath+": "+err.Error())
			continue
		}
		res.Beside = append(res.Beside, hostPath)
	}
}

// moveBesideAside frees a beside file's name by renaming what holds it, and
// reports whether the name is now free.
func moveBesideAside(ctx context.Context, c *client.Client, sidecarID, dir, name string, res *HostReconstructResult) bool {
	target := dir + "/" + name
	aside := name + displacedSuffix + "-" + composeTimestamp(time.Now())
	moveAside := "if [ -e " + shQuote(target) + " ]; then mv -n " + shQuote(target) + " " + shQuote(dir+"/"+aside) +
		" && [ ! -e " + shQuote(target) + " ] && echo " + besideMoved + "; else echo " + besideAbsent + "; fi"
	out, _ := ExecCapture(ctx, c, sidecarID, []string{"sh", "-c", moveAside})
	switch strings.TrimSpace(string(out)) {
	case besideMoved:
		res.BesideDisplaced = append(res.BesideDisplaced, path.Join(res.Dir, aside))
		return true
	case besideAbsent:
		return true
	}
	return false
}

// writeNewHostFile creates target with content, born 0600, only where nothing
// is: noclobber makes the check and the create one step, so a file that appears
// in between is never truncated and a symlink at the name is never followed. A
// refusal for that reason is errHostFileTaken.
func writeNewHostFile(ctx context.Context, c *client.Client, sidecarID, target string, content []byte) error {
	err := ExecStdin(ctx, c, sidecarID, []string{"sh", "-c", "set -C; umask 077; cat > " + shQuote(target)}, bytes.NewReader(content))
	if err == nil {
		return nil
	}
	if hostPathTaken(ctx, c, sidecarID, target) {
		return errHostFileTaken
	}
	return err
}

// hostPathTaken reports whether anything, a dangling symlink included, holds target.
func hostPathTaken(ctx context.Context, c *client.Client, sidecarID, target string) bool {
	out, err := ExecCapture(ctx, c, sidecarID, []string{"sh", "-c",
		"{ [ -e " + shQuote(target) + " ] || [ -L " + shQuote(target) + " ]; } && echo yes || echo no"})
	return err == nil && strings.TrimSpace(string(out)) == "yes"
}

// composeWriteTarget decides which file a reconstruction goes to, given which
// compose files are already in the folder.
//
// The recorded name is the one this stack was deployed from, so when it is there
// it is the file to compare with and, if different, to replace. When it is not
// there and the folder holds a standard name, that one is the target: writing
// the recorded name beside it would leave a file nothing reads.
//
// plainComposeReads is the standard file a `docker compose` with no -f reads in
// that folder once the target is in place, when that is not the target itself:
// either a standard name ahead of it in Compose's order, or any standard name
// when the stack is deployed from a name of its own. Empty when a plain
// `docker compose` reads the target, or reads nothing. Pure.
func composeWriteTarget(recorded string, present map[string]bool) (target, plainComposeReads string) {
	target = recorded
	firstStandardPresent := ""
	for _, name := range standardComposeNames {
		if present[name] {
			firstStandardPresent = name
			break
		}
	}
	if !present[recorded] && firstStandardPresent != "" {
		target = firstStandardPresent
	}
	for _, name := range standardComposeNames {
		if name == target {
			return target, ""
		}
		if present[name] {
			return target, name
		}
	}
	return target, ""
}

// existingComposeNames reports which standard compose filenames — plus the
// recorded one, whatever it is called — are already in the directory.
func existingComposeNames(ctx context.Context, c *client.Client, sidecarID, dir, recorded string) map[string]bool {
	out := map[string]bool{}
	names := standardComposeNames
	if !slices.Contains(names, recorded) {
		names = append(slices.Clone(names), recorded)
	}
	for _, n := range names {
		if res, err := ExecCapture(ctx, c, sidecarID, []string{"sh", "-c",
			"[ -f " + shQuote(dir+"/"+n) + " ] && echo yes || echo no"}); err == nil && strings.TrimSpace(string(res)) == "yes" {
			out[n] = true
		}
	}
	return out
}

// sameContent reports whether a file already holds exactly what is about to be
// written, by comparing digests inside the sidecar so the file itself never has
// to be read back out (a compose file holds resolved environment values, and
// those include passwords).
//
// False whenever it cannot tell. Answering "same" on a failed comparison would
// skip a write that was needed; answering "different" only costs one rename.
func sameContent(ctx context.Context, c *client.Client, sidecarID, file string, want []byte) bool {
	out, err := ExecCapture(ctx, c, sidecarID, []string{"sh", "-c",
		"sha256sum " + shQuote(file) + " 2>/dev/null | awk '{print $1}'"})
	if err != nil {
		return false
	}
	have := strings.TrimSpace(string(out))
	if len(have) != 64 {
		return false // no sha256sum in the sidecar, or an unreadable file
	}
	return have == fmt.Sprintf("%x", sha256.Sum256(want))
}

// shQuote single-quotes a string for safe embedding in a /bin/sh command. Every
// value passed here has already been validated to the safe-component grammar (no
// single quotes possible), so this is defense-in-depth, not the primary guard.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
