package dockercli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
)

// A compose project's own folder: its scripts, READMEs and config beside the
// compose file (step 24). Captured through a sidecar that sees only that folder,
// read-only, and restored through one that sees only that folder too (SP-4: it
// used to see the folder's parent, and so every project beside this one).

const (
	projectFolderMount = "/dockback-project"
	// ProjectFolderIgnoreFile lists, in the project folder, what to leave out.
	ProjectFolderIgnoreFile = ".dockbackignore"
	// maxProjectListBytes bounds the listing, so a project rooted somewhere vast
	// is refused instead of walked into memory.
	maxProjectListBytes = 8 << 20
	// maxProjectIgnoreBytes bounds the ignore file read.
	maxProjectIgnoreBytes  = 64 << 10
	projectSidecarLifetime = "900"
	// projectStagingDir is where a restore extracts to before copying across
	// what is missing. It is in the sidecar's own filesystem, so nothing is left
	// on the host and it goes when the sidecar does.
	projectStagingDir     = "/tmp/dockback-project-staging"
	projectSidecarTimeout = 15 * time.Minute
)

// ErrProjectFolderTooBig stops a capture that outgrew its cap.
var ErrProjectFolderTooBig = errors.New("the project folder is larger than the capture allows")

// ErrProjectFolderTooManyEntries refuses a folder too large to list.
var ErrProjectFolderTooManyEntries = errors.New("the project folder has too many entries to capture")

// ProjectFolder is a read-only view of one project folder on a node.
type ProjectFolder struct {
	c       *client.Client
	id      string
	omitted []string
}

// OpenProjectFolder starts the read-only sidecar. The folder is mounted through
// the mount API, which refuses a missing source instead of creating it: reading
// a project must never conjure up its folder.
func OpenProjectFolder(ctx context.Context, c *client.Client, dir string) (*ProjectFolder, error) {
	if _, _, err := validateHostPath(dir, "project folder"); err != nil {
		return nil, err
	}
	if err := ensureSidecar(ctx, c); err != nil {
		return nil, err
	}
	created, err := createHelper(ctx, c,
		&container.Config{Image: sidecarRef(), Cmd: []string{"sleep", projectSidecarLifetime}, Labels: sidecarLabels()},
		confineHelper(&container.HostConfig{Mounts: []mount.Mount{{Type: mount.TypeBind, Source: dir, Target: projectFolderMount, ReadOnly: true}}}))
	if err != nil {
		return nil, fmt.Errorf("project folder sidecar: %w", err)
	}
	if err := c.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		removeContainer(c, created.ID)
		return nil, fmt.Errorf("project folder sidecar start: %w", err)
	}
	return &ProjectFolder{c: c, id: created.ID}, nil
}

// Close removes the sidecar.
func (p *ProjectFolder) Close() { removeContainer(p.c, p.id) }

// Owner returns the folder's own "uid:gid", or "" when it cannot be read. A
// restore that finds the folder gone gives it back to this owner.
func (p *ProjectFolder) Owner(ctx context.Context) string {
	out, err := ExecCapture(ctx, p.c, p.id, []string{"stat", "-c", "%u:%g", projectFolderMount})
	owner := strings.TrimSpace(string(out))
	if err != nil || !ownerRe.MatchString(owner) {
		return ""
	}
	return owner
}

// Mode records the project root itself, which is not an entry in its tar.
func (p *ProjectFolder) Mode(ctx context.Context) string {
	out, err := ExecCapture(ctx, p.c, p.id, []string{"stat", "-c", "%a", projectFolderMount})
	mode := strings.TrimSpace(string(out))
	if _, perr := strconv.ParseUint(mode, 8, 12); err != nil || perr != nil {
		return ""
	}
	return mode
}

func (p *ProjectFolder) OmittedEntries() []string { return append([]string(nil), p.omitted...) }

// EntrySizes measures only metadata, never the large file's contents. Output has
// one numeric record per input, so spaces and tabs in names remain unambiguous.
func (p *ProjectFolder) EntrySizes(ctx context.Context, names []string) (map[string]int64, error) {
	if len(names) == 0 {
		return map[string]int64{}, nil
	}
	paths := make([]string, len(names))
	for i, name := range names {
		paths[i] = projectFolderMount + "/" + name
	}
	out, err := ExecStdinCapture(ctx, p.c, p.id, []string{"xargs", "-0", "stat", "-c", "%s %f"}, strings.NewReader(strings.Join(paths, "\x00")+"\x00"))
	if err != nil {
		return nil, fmt.Errorf("measuring the project folder: %w", err)
	}
	return projectEntrySizes(names, string(out))
}

func projectEntrySizes(names []string, output string) (map[string]int64, error) {
	lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	if len(lines) != len(names) {
		return nil, errors.New("project file size listing is incomplete")
	}
	sizes := make(map[string]int64, len(names))
	for i, line := range lines {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, errors.New("project file size listing is invalid")
		}
		size, serr := strconv.ParseInt(fields[0], 10, 64)
		mode, merr := strconv.ParseUint(fields[1], 16, 32)
		if serr != nil || merr != nil || size < 0 {
			return nil, errors.New("project file size listing is invalid")
		}
		if mode&0170000 != 0100000 {
			size = 0
		} // dirs and links have no tar payload
		sizes[names[i]] = size
	}
	return sizes, nil
}

// Entries lists every path in the folder, relative, without walking into the
// pruned paths (relative) or into any folder with one of the pruned names.
// Names holding a newline cannot be handed to tar and are left out.
func (p *ProjectFolder) Entries(ctx context.Context, prunePaths, pruneNames []string) ([]string, error) {
	cmd := []string{"find", projectFolderMount, "-mindepth", "1"}
	var prune []string
	for _, rel := range prunePaths {
		prune = append(prune, "-o", "-path", projectFolderMount+"/"+rel)
	}
	for _, name := range pruneNames {
		prune = append(prune, "-o", "-name", name)
	}
	if len(prune) > 0 {
		cmd = append(cmd, "(")
		cmd = append(cmd, prune[1:]...)
		cmd = append(cmd, ")", "-prune", "-o")
	}
	cmd = append(cmd, "-print0")
	var listing bytes.Buffer
	lw := &limitedWriter{w: &listing, n: maxProjectListBytes}
	if err := ExecStream(ctx, p.c, p.id, cmd, lw); err != nil {
		return nil, fmt.Errorf("listing the project folder: %w", err)
	}
	if lw.over {
		return nil, ErrProjectFolderTooManyEntries
	}
	var entries []string
	p.omitted = nil
	for _, name := range strings.Split(listing.String(), "\x00") {
		rel, ok := strings.CutPrefix(name, projectFolderMount+"/")
		if !ok || rel == "" {
			continue
		}
		if strings.Contains(rel, "\n") {
			p.omitted = append(p.omitted, rel)
			continue
		}
		entries = append(entries, rel)
	}
	return entries, nil
}

// ReadFile returns a small file from the folder, or nil when there is none.
func (p *ProjectFolder) ReadFile(ctx context.Context, rel string) []byte {
	var out bytes.Buffer
	lw := &limitedWriter{w: &out, n: maxProjectIgnoreBytes}
	if err := ExecStream(ctx, p.c, p.id, []string{"cat", projectFolderMount + "/" + rel}, lw); err != nil {
		return nil
	}
	return out.Bytes()
}

// Tar writes a tar of exactly these paths to w: folders with their own owner and
// mode, and nothing beneath a folder unless it is listed too. It stops with
// ErrProjectFolderTooBig past maxBytes, and returns how many bytes it wrote.
func (p *ProjectFolder) Tar(ctx context.Context, rels []string, w io.Writer, maxBytes int64) (int64, error) {
	const listFile = "/tmp/dockback-project.list"
	if err := ExecStdin(ctx, p.c, p.id, []string{"sh", "-c", "cat > " + listFile}, strings.NewReader(strings.Join(rels, "\n")+"\n")); err != nil {
		return 0, fmt.Errorf("handing the project list to tar: %w", err)
	}
	capped := &abortingWriter{w: w, left: maxBytes}
	err := ExecStream(ctx, p.c, p.id, []string{"tar", "-cf", "-", "-C", projectFolderMount, "--no-recursion", "-T", listFile}, capped)
	if capped.over {
		return maxBytes - capped.left, ErrProjectFolderTooBig
	}
	return maxBytes - capped.left, err
}

// abortingWriter fails the stream once it has carried left bytes, so an
// oversized capture stops instead of being read to the end.
type abortingWriter struct {
	w    io.Writer
	left int64
	over bool
}

func (a *abortingWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > a.left {
		a.over = true
		return 0, ErrProjectFolderTooBig
	}
	a.left -= int64(len(p))
	return a.w.Write(p)
}

// projectRestoreScript extracts into a staging folder of the sidecar's own, then
// adds to the target only the entries it lacks, one at a time, parents first
// (FIX-057). An entry the target already has is the operator's and is left
// exactly as it is, contents, owner and mode: a folder that is already there is
// not replaced or re-moded, and what it lacks inside is still added. BusyBox
// tar's own -k gives up at the first file that exists, so it cannot do this.
//
// It used to hand each top-level entry to cp -an. For a folder the target
// already had, BusyBox copied nothing below it, so a file missing from a
// half-restored folder stayed missing and the restore failed; GNU cp added the
// file and changed the existing folder's mode on the way. Doing the walk here
// makes both behave the same.
//
// Nothing is written through a link: an entry whose place in the target is
// reached through a symlink, or lies under something that is not a folder, is
// skipped, because that place is the operator's to decide. Each entry it adds
// is checked afterwards to carry the owner and mode it was given. It prints how
// many files were already there and kept.
const projectRestoreScript = `target="$1"; staging="$2"; owner="$3"
rm -rf "$staging" && mkdir -p "$staging" || exit 1
checks=$(mktemp) || exit 1
trap 'rm -rf "$staging"; rm -f "$checks"' EXIT INT TERM
tar -xf - -C "$staging" || exit 1
[ -z "$owner" ] || chown -R "$owner" "$staging" || exit 1
root=$(cd "$target" && pwd -P) || exit 1
kept=$(cd "$staging" && find . ! -type d | while IFS= read -r f; do [ -e "$target/$f" ] && echo x; done | wc -l)
(cd "$staging" && find . | while IFS= read -r rel; do
  [ "$rel" = . ] && continue
  if [ -e "$target/$rel" ] || [ -L "$target/$rel" ]; then continue; fi
  parent=$(dirname "$rel")
  [ -d "$target/$parent" ] || continue
  [ "$parent" = . ] || [ "$(cd "$target/$parent" && pwd -P)" = "$root/${parent#./}" ] || continue
  meta=$(stat -c '%u:%g|%a' "$rel") || exit 1
  if [ -d "$rel" ] && [ ! -L "$rel" ]; then
    mkdir "$target/$rel" && chown "${meta%%|*}" "$target/$rel" && chmod "${meta##*|}" "$target/$rel" || exit 1
  else
    cp -a "$rel" "$target/$rel" || exit 1
  fi
  printf '%s|%s\n' "$meta" "$rel"
done) > "$checks" || exit 1
while IFS='|' read -r expected_owner expected_mode rel; do
  actual=$(stat -c '%u:%g|%a' "$target/$rel") || exit 1
  [ "$actual" = "$expected_owner|$expected_mode" ] || { echo "restored project metadata differs: $rel"; exit 1; }
done < "$checks"
echo "kept=$kept"`

// RestoreProjectFolder extracts a captured project folder into dir, writing only
// what is missing: an existing file is the operator's and is never replaced. The
// files it adds belong to owner, the folder's owner on this machine, when one is
// given: the numbers they carried on the source machine can name someone else
// here. It returns how many existing files were kept as they were.
func RestoreProjectFolder(ctx context.Context, c *client.Client, dir, owner string, archive io.Reader, modes ...string) (int, error) {
	parent, base, err := validateHostStackDir(dir)
	if err != nil {
		return 0, err
	}
	if owner != "" && !ownerRe.MatchString(owner) {
		return 0, fmt.Errorf("refusing to give the project folder's files to %q: not a uid:gid", owner)
	}
	mode := ""
	if len(modes) > 0 {
		mode = modes[0]
	}
	if mode != "" && !modeRe.MatchString(mode) {
		return 0, fmt.Errorf("invalid recorded project directory mode %q", mode)
	}
	ctx, cancel := context.WithTimeout(ctx, projectSidecarTimeout)
	defer cancel()
	if err := ensureSidecar(ctx, c); err != nil {
		return 0, err
	}
	// The folder itself, which Docker creates (mkdir -p) if missing.
	created, err := createHelper(ctx, c,
		&container.Config{Image: sidecarRef(), Cmd: []string{"sleep", projectSidecarLifetime}, Labels: sidecarLabels()},
		confineHelper(&container.HostConfig{Binds: []string{path.Join(parent, base) + ":" + hostReconstructMount}}))
	if err != nil {
		return 0, fmt.Errorf("project restore sidecar: %w", err)
	}
	defer removeContainer(c, created.ID)
	if err := c.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		return 0, fmt.Errorf("project restore sidecar start: %w", err)
	}
	out, err := ExecStdinCapture(ctx, c, created.ID, []string{"sh", "-c", projectRestoreScript, "sh", hostReconstructMount, projectStagingDir, owner}, archive)
	if err != nil {
		return 0, fmt.Errorf("extracting the project folder into %s: %w", dir, err)
	}
	actualOwner, err := applyHostMetadata(ctx, c, created.ID, hostReconstructMount, owner, mode)
	if err != nil {
		return 0, fmt.Errorf("project folder %s metadata: %w", dir, err)
	}
	if err := verifyHostProjectAccess(ctx, c, created.ID, hostReconstructMount, actualOwner, nil); err != nil {
		return 0, err
	}
	kept, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(lastLine(out), "kept=")))
	return kept, nil
}
