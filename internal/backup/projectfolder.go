package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/client"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// The project folder (step 24). Only the compose files named in the labels and
// the .env were captured, so in the 2026-10-04 recovery forgejo's scripts and
// README had to come back from a how-to guide. Now the whole folder rides in
// the archive, minus the bind-mounted data, which the volume capture owns.

const (
	// projectFolderMember is the work-dir name of the captured folder; it sits
	// in the archive at config/project-folder.tar.
	projectFolderMember = "project-folder.tar"
	// maxProjectFolderBytes caps the capture. A project folder holds scripts and
	// config; anything bigger is data that belongs in a bind mount, or noise for
	// a .dockbackignore.
	maxProjectFolderBytes = 64 << 20
	// composeWorkingDirLabel is where Compose records the project's folder.
	composeWorkingDirLabel = "com.docker.compose.project.working_dir"
	// Standalone containers have no Compose label. This explicit opt-in names
	// only their deployment directory; OpenProjectFolder applies the same scope
	// validation as it does to Compose projects.
	projectDirLabel = dockercli.ProjectDirLabel
)

// projectFolderDefaultIgnores are never worth carrying, at any depth: rebuilt by
// a tool, or history kept elsewhere.
var projectFolderDefaultIgnores = []string{".git", "node_modules", "__pycache__", ".cache"}

// ProjectFolderRef records the captured project folder.
type ProjectFolderRef struct {
	Dir string `json:"dir"`
	// Owner is the folder's own "uid:gid" when it was captured. A restore that
	// finds the folder gone gives it back to this owner: the helper that
	// rebuilds it is given the folder alone, so it cannot ask who owns the
	// folder above it.
	Owner   string `json:"owner,omitempty"`
	Mode    string `json:"mode,omitempty"`
	Entries int    `json:"entries,omitempty"`
	Bytes   int64  `json:"bytes,omitempty"`
	// LeftOut are the bind-mounted paths and ignore patterns not captured.
	LeftOut []string `json:"left_out,omitempty"`
	// Skipped says why nothing was captured.
	Skipped string `json:"skipped,omitempty"`
	// Omitted names inputs that could not fit or could not be captured. Deliberate
	// exclusions stay in LeftOut and do not imply an incomplete capture.
	Omitted []ConfigurationOmission `json:"omitted,omitempty"`
}

// ConfigurationOmission is a missing deployment input, separate from data mounts.
type ConfigurationOmission struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// ConfigInput records one input in the order Compose received it. Archive is its
// full archive member name, not a destination host path.
type ConfigInput struct {
	Kind     string `json:"kind"`
	Source   string `json:"source"`
	Relative string `json:"relative_path,omitempty"`
	Archive  string `json:"archive,omitempty"`
	Order    int    `json:"order"`
	Skipped  string `json:"skipped,omitempty"`
}

func (m *Manifest) ConfigurationIssues() []ConfigurationOmission {
	if m == nil {
		return nil
	}
	var issues []ConfigurationOmission
	if f := m.ProjectFolder; f != nil {
		// Older captures used Skipped for an empty, intentionally excluded tree.
		if f.Skipped != "" && f.Skipped != "nothing in it beyond the bind-mounted data" {
			issues = append(issues, ConfigurationOmission{Path: f.Dir, Reason: f.Skipped})
		}
		for _, omission := range f.Omitted {
			covered := false
			for _, input := range m.ConfigInputs {
				if input.Source == omission.Path && input.Archive != "" && configInputIssue(m, input) == "" {
					covered = true
					break
				}
			}
			if !covered {
				issues = append(issues, omission)
			}
		}
	}
	for _, in := range m.ConfigInputs {
		if issue := configInputIssue(m, in); issue != "" {
			issues = append(issues, ConfigurationOmission{Path: in.Source, Reason: issue})
		}
	}
	return issues
}

func (m *Manifest) HasIncompleteConfiguration() bool { return len(m.ConfigurationIssues()) != 0 }

// parseProjectIgnore reads a .dockbackignore: one pattern per line, blank lines
// and # comments skipped. Pure.
func parseProjectIgnore(content []byte) []string {
	var patterns []string
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		patterns = append(patterns, line)
	}
	return patterns
}

// ignoredBy reports whether rel, or a folder above it, matches a pattern, the
// way .gitignore reads one: a pattern with no slash matches a name at any depth
// (*.log, node_modules); one with a slash, or a leading slash, matches from the
// project's root (data/cache, /build). Pure.
func ignoredBy(rel string, patterns []string) bool {
	for _, raw := range patterns {
		anchored := strings.HasPrefix(raw, "/") || strings.Contains(strings.Trim(raw, "/"), "/")
		pattern := strings.Trim(raw, "/")
		if pattern == "" {
			continue
		}
		if anchored {
			if excludedByAny(rel, []string{pattern}) {
				return true
			}
			continue
		}
		for _, name := range strings.Split(rel, "/") {
			if matched, _ := path.Match(pattern, name); matched {
				return true
			}
		}
	}
	return false
}

// bindPathsUnder lists the bind-mount sources inside dir, relative to it. The
// volume capture owns those, captured or deliberately left out. Pure.
func bindPathsUnder(sources []string, dir string) []string {
	var rels []string
	for _, source := range sources {
		rel, err := filepath.Rel(dir, source)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
			continue
		}
		rels = append(rels, filepath.ToSlash(rel))
	}
	slices.Sort(rels)
	return slices.Compact(rels)
}

// stackBindSources lists the bind-mount sources of every container in this
// container's compose project, its own included. A project folder holds the
// bind-mounted data of all its services, and each service's own backup owns
// its share. Leaving out only this container's let a side-car with no mounts
// of its own walk into its siblings' data — a document library, a live
// database — and either carry it or trip the size cap.
func stackBindSources(ctx context.Context, cli *client.Client, insp types.ContainerJSON) []string {
	var sources []string
	for _, m := range insp.Mounts {
		if m.Type == "bind" {
			sources = append(sources, m.Source)
		}
	}
	project := insp.Config.Labels[composeProjectLabel]
	if project == "" {
		return sources
	}
	containers, err := dockercli.ListContainers(ctx, cli)
	if err != nil {
		return sources
	}
	for _, c := range containers {
		if c.Stack == project {
			sources = append(sources, dockerBindSources(c.Mounts)...)
		}
	}
	return sources
}

// dockerBindSources lists the sources of the bind mounts among mounts. Pure.
func dockerBindSources(mounts []dockercli.Mount) []string {
	var sources []string
	for _, m := range mounts {
		if m.Type == "bind" {
			sources = append(sources, m.Source)
		}
	}
	return sources
}

// selectProjectEntries keeps the entries no pattern ignores, sorted so every
// folder comes before what is in it. Pure.
func selectProjectEntries(entries, ignores []string) []string {
	kept := slices.DeleteFunc(slices.Clone(entries), func(rel string) bool { return ignoredBy(rel, ignores) })
	slices.Sort(kept)
	return kept
}

// budgetProjectEntries reserves space for tar headers and its end records, then
// admits smaller inputs first. One large unmounted file must not cost the small
// configuration and scripts beside it. The streaming cap remains a final guard
// against files growing after this measurement.
func budgetProjectEntries(entries []string, sizes map[string]int64, limit int64) (keep, omitted []string) {
	ordered := slices.Clone(entries)
	cost := func(name string) int64 {
		bytes, known := sizes[name]
		if !known {
			return limit + 1
		}
		if bytes < 0 || bytes > limit {
			return limit + 1
		}
		return ((bytes+511)/512)*512 + 4096 + int64(len(name)/512)*512
	}
	slices.SortFunc(ordered, func(a, b string) int {
		if cost(a) < cost(b) {
			return -1
		}
		if cost(a) > cost(b) {
			return 1
		}
		return strings.Compare(a, b)
	})
	remaining := limit - 10240
	for _, name := range ordered {
		if n := cost(name); n <= remaining {
			keep = append(keep, name)
			remaining -= n
		} else {
			omitted = append(omitted, name)
		}
	}
	slices.Sort(keep)
	slices.Sort(omitted)
	return keep, omitted
}

func projectFolderDir(labels map[string]string) string {
	if dir := strings.TrimSpace(labels[composeWorkingDirLabel]); dir != "" {
		return dir
	}
	return strings.TrimSpace(labels[projectDirLabel])
}

// captureProjectFolder captures the compose project's folder into the work dir.
// Best-effort: a folder that cannot be captured is recorded with the reason,
// and the backup carries on.
func (e *Engine) captureProjectFolder(ctx context.Context, cli *client.Client, id string, insp types.ContainerJSON, work string) *ProjectFolderRef {
	if insp.Config == nil {
		return nil
	}
	dir := projectFolderDir(insp.Config.Labels)
	if dir == "" {
		return nil
	}
	ref := &ProjectFolderRef{Dir: dir}
	skip := func(reason string) *ProjectFolderRef {
		ref.Skipped = reason
		e.logf(id, "INFO", "Project folder %s not captured: %s", dir, reason)
		return ref
	}
	folder, err := dockercli.OpenProjectFolder(ctx, cli, dir)
	if err != nil {
		return skip(err.Error())
	}
	defer folder.Close()
	ref.Owner = folder.Owner(ctx)
	ref.Mode = folder.Mode(ctx)
	binds := bindPathsUnder(stackBindSources(ctx, cli, insp), dir)
	entries, err := folder.Entries(ctx, binds, projectFolderDefaultIgnores)
	if err != nil {
		return skip(err.Error())
	}
	ignores := parseProjectIgnore(folder.ReadFile(ctx, dockercli.ProjectFolderIgnoreFile))
	keep := selectProjectEntries(entries, ignores)
	ref.LeftOut = append(append(binds, projectFolderDefaultIgnores...), ignores...)
	for _, omitted := range folder.OmittedEntries() {
		ref.Omitted = append(ref.Omitted, ConfigurationOmission{Path: filepath.Join(dir, omitted), Reason: "file name cannot be represented by the project archive"})
	}
	if len(keep) == 0 {
		return ref
	}
	sizes, err := folder.EntrySizes(ctx, keep)
	if err != nil {
		return skip(err.Error())
	}
	keep, omitted := budgetProjectEntries(keep, sizes, maxProjectFolderBytes)
	for _, name := range omitted {
		ref.Omitted = append(ref.Omitted, ConfigurationOmission{Path: filepath.Join(dir, name), Reason: "project archive size limit; add an explicit data mount or adjust .dockbackignore"})
	}
	if len(keep) == 0 {
		return ref
	}
	out := filepath.Join(work, projectFolderMember)
	f, err := os.OpenFile(out, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return skip(err.Error())
	}
	written, terr := folder.Tar(ctx, keep, f, maxProjectFolderBytes)
	if cerr := f.Close(); terr == nil {
		terr = cerr
	}
	if terr != nil {
		_ = os.Remove(out)
		if errors.Is(terr, dockercli.ErrProjectFolderTooBig) {
			e.logf(id, "WARN", "Project folder %s is over %s, so it was not captured. List what to leave out in %s/%s.",
				dir, humanBytes(maxProjectFolderBytes), dir, dockercli.ProjectFolderIgnoreFile)
			ref.Skipped = "over " + humanBytes(maxProjectFolderBytes)
			return ref
		}
		return skip(terr.Error())
	}
	ref.Entries, ref.Bytes = len(keep), written
	if len(ref.Omitted) > 0 {
		e.logf(id, "WARN", "Project configuration is incomplete: %d path(s) could not be captured; see the backup's configuration coverage", len(ref.Omitted))
	}
	e.logf(id, "INFO", "Captured the project folder %s: %d entries, %s, without its bind-mounted data", dir, len(keep), humanBytes(written))
	return ref
}

// recordedFolderOwner is the owner the project's folder had when this backup
// captured it, or "" when the backup does not say.
func recordedFolderOwner(man *Manifest) string {
	if man == nil || man.ProjectFolder == nil {
		return ""
	}
	return man.ProjectFolder.Owner
}

// restoreProjectFolder puts the captured project folder back into dir, filling
// in only what is missing. Best-effort and logged: the containers and their data
// are back either way.
func (e *Engine) restoreProjectFolder(ctx context.Context, cli *client.Client, b *store.Backup, man *Manifest, source, logID, dir, owner string, created ...bool) error {
	if man == nil || man.ProjectFolder == nil {
		return nil
	}
	mode := ""
	if len(created) > 0 && created[0] {
		mode = man.ProjectFolder.Mode
	}
	if man.ProjectFolder.Entries == 0 {
		if mode == "" {
			return nil
		}
		// An intentionally empty/ignored project still has its own directory
		// permissions. Apply those to a newly created destination without needing
		// an auxiliary project archive or changing an existing directory.
		var empty bytes.Buffer
		if err := tar.NewWriter(&empty).Close(); err != nil {
			return err
		}
		_, err := dockercli.RestoreProjectFolder(ctx, cli, dir, owner, &empty, mode)
		if err != nil {
			return fmt.Errorf("restoring project directory metadata: %w", err)
		}
		return nil
	}
	var kept int
	found := false
	err := e.streamArchive(ctx, b, source, func(tr *tar.Reader, hdr *tar.Header) (bool, error) {
		if strings.TrimPrefix(hdr.Name, "./") != layoutPath(projectFolderMember) {
			return true, nil
		}
		found = true
		var rerr error
		kept, rerr = dockercli.RestoreProjectFolder(ctx, cli, dir, owner, tr, mode)
		return false, rerr
	})
	switch {
	case err != nil:
		e.logf(logID, "WARN", "The project folder's other files were not restored into %s: %v", dir, err)
		return fmt.Errorf("the project folder's other files were not restored: %w", err)
	case !found:
		e.logf(logID, "WARN", "The backup records a project folder, but the archive holds none to restore into %s", dir)
		return fmt.Errorf("the backup records a project folder, but the archive holds none")
	case kept > 0:
		e.logf(logID, "INFO", "Restored the project folder's other files into %s (scripts, READMEs, config). %d file(s) already there were kept as they are.", dir, kept)
	default:
		e.logf(logID, "INFO", "Restored the project folder's other files into %s (scripts, READMEs, config)", dir)
	}
	return nil
}
