package backup

import (
	"context"
	"fmt"
	"maps"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/client"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// A restore in place beside another running writer.
//
// A restore stops the container it restores and nothing else. A second
// container with the same folder mounted read-write keeps writing through the
// whole restore: its log, its heartbeat, whatever it appends to. The content
// check reads every restored file back before the container starts, so it found
// that one file no longer held what the backup held, called it a file that came
// back wrong, and failed the restore. The rollback ran the same check over the
// same folder and failed the same way, which left the container down over a
// file nothing had restored badly.
//
// A file that differs is set aside (named, and not counted against the
// restore) only when both of these hold:
//
//   - another container is running with that file mounted read-write, and
//   - the file was modified after this restore began writing, and not to the
//     time the backup recorded for it.
//
// The second is what keeps this from excusing a restore that went wrong. tar
// stamps every file it writes with the time the file had when it was backed
// up: before this restore began and, unless the file was changing while the
// backup was taken, exactly the time the backup recorded. So a file tar wrote
// wrongly is not set aside, and neither is one it never wrote, which still
// carries the time it had before the restore began.

const (
	containerStateRunning = "running"
	mountTypeVolume       = "volume"

	// maxFilesAskedAfter bounds how many differing files the node is asked
	// about. Each one is an argument to a single command, and a command line has
	// a size limit; past this many, the rest stay counted as they were found.
	maxFilesAskedAfter = 256

	// modificationTimesScript prints the node's clock, then one line for each
	// path it is given, in the order given: when that file was last modified, or
	// a dash. The paths are arguments and are never printed back, so a name can
	// neither run as script nor be read as an answer.
	modificationTimesScript = `date +%s; for file in "$@"; do stat -c %Y -- "$file" 2>/dev/null || echo -; done`
)

// otherWriter is a running container, other than the one being restored, and
// what it has mounted read-write.
type otherWriter struct {
	Name   string
	Mounts []dockercli.Mount
}

// otherWritersAmong picks the containers that can be writing while this restore
// runs: running, not the target, and holding at least one read-write mount.
func otherWritersAmong(containers []*dockercli.Container, targetID string) []otherWriter {
	var writers []otherWriter
	for _, candidate := range containers {
		if candidate == nil || candidate.ID == targetID || candidate.State != containerStateRunning {
			continue
		}
		writable := readWriteMounts(candidate.Mounts)
		if len(writable) == 0 {
			continue
		}
		writers = append(writers, otherWriter{Name: candidate.Name, Mounts: writable})
	}
	return writers
}

func readWriteMounts(mounts []dockercli.Mount) []dockercli.Mount {
	var writable []dockercli.Mount
	for _, mount := range mounts {
		if mount.RW {
			writable = append(writable, mount)
		}
	}
	return writable
}

// holdsPath reports whether a mount at this location holds the path: the
// location itself, for a mount that is a single file, or anything inside it.
func holdsPath(location, filePath string) bool {
	return location == filePath || pathContains(location, filePath)
}

// mountHolding is the target's mount a file lives in: with one mount inside
// another, the inner one.
func mountHolding(filePath string, targetMounts []dockercli.Mount) (dockercli.Mount, bool) {
	var holding dockercli.Mount
	found := false
	for _, mount := range targetMounts {
		destination := normalizeMountDest(mount.Destination)
		if destination == "" || !holdsPath(destination, filePath) {
			continue
		}
		if found && len(destination) <= len(normalizeMountDest(holding.Destination)) {
			continue
		}
		holding, found = mount, true
	}
	return holding, found
}

// givesTheSameFile reports whether a writer's mount gives it the file the
// target holds at filePath, in the mount `holding`.
//
// A named volume is the same data wherever it is mounted. Anything else is
// compared as a place on the host: the file's own, and whether the writer's
// mount is that file or a folder above it. A writer that mounts only a
// subfolder reaches what is in that subfolder and nothing beside it.
func givesTheSameFile(writerMount, holding dockercli.Mount, filePath string) bool {
	bothVolumes := writerMount.Type == mountTypeVolume && holding.Type == mountTypeVolume
	if bothVolumes && holding.Name != "" && holding.Name == writerMount.Name {
		return true
	}
	if holding.Source == "" || writerMount.Source == "" {
		return false
	}
	withinMount := strings.TrimPrefix(filePath, normalizeMountDest(holding.Destination))
	onHost := path.Join(holding.Source, withinMount)
	return holdsPath(path.Clean(writerMount.Source), onHost)
}

// writersReaching names the other writers that have this file mounted
// read-write, sorted.
func writersReaching(filePath string, targetMounts []dockercli.Mount, writers []otherWriter) []string {
	holding, found := mountHolding(filePath, targetMounts)
	if !found {
		return nil
	}
	var names []string
	for _, writer := range writers {
		reaches := func(mount dockercli.Mount) bool { return givesTheSameFile(mount, holding, filePath) }
		if slices.ContainsFunc(writer.Mounts, reaches) {
			names = append(names, writer.Name)
		}
	}
	slices.Sort(names)
	return names
}

// restoredFilePath is where an indexed file is on the target: the index names
// it without its leading slash.
func restoredFilePath(indexPath string) string { return "/" + indexPath }

// writersByFile maps each differing file another writer reaches to the writers
// that reach it. A file nobody else reaches is absent.
func writersByFile(different []string, targetMounts []dockercli.Mount, writers []otherWriter) map[string][]string {
	reached := map[string][]string{}
	for _, indexPath := range different {
		names := writersReaching(restoredFilePath(indexPath), targetMounts, writers)
		if len(names) > 0 {
			reached[indexPath] = names
		}
	}
	return reached
}

// filesToAskAfter are the differing files worth asking the node about: the ones
// another writer reaches, in the order given, and no more than
// maxFilesAskedAfter of them.
func filesToAskAfter(different []string, writers map[string][]string) []string {
	var asked []string
	for _, indexPath := range different {
		if len(asked) == maxFilesAskedAfter {
			break
		}
		if len(writers[indexPath]) > 0 {
			asked = append(asked, indexPath)
		}
	}
	return asked
}

func modificationTimesCommand(indexPaths []string) []string {
	command := []string{"/bin/sh", "-c", modificationTimesScript, "sh"}
	for _, indexPath := range indexPaths {
		command = append(command, restoredFilePath(indexPath))
	}
	return command
}

// parseModificationTimes reads the probe back: the node's clock on the first
// line, then one line per file asked after, in the order asked. A file the node
// could not stat is left out, so nothing is known about it.
func parseModificationTimes(out string, asked []string) (nodeNow int64, modifiedAt map[string]int64, err error) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != len(asked)+1 {
		return 0, nil, fmt.Errorf("asked after %d file(s) and %d line(s) came back", len(asked), len(lines))
	}
	nodeNow, err = strconv.ParseInt(strings.TrimSpace(lines[0]), 10, 64)
	if err != nil {
		return 0, nil, fmt.Errorf("the node's clock read %q", lines[0])
	}
	modifiedAt = map[string]int64{}
	for position, indexPath := range asked {
		seconds, unreadable := strconv.ParseInt(strings.TrimSpace(lines[position+1]), 10, 64)
		if unreadable != nil {
			continue
		}
		modifiedAt[indexPath] = seconds
	}
	return nodeNow, modifiedAt, nil
}

// restoreBeganOnNode places the moment this restore began writing on the node's
// own clock, which is the clock its files are stamped by. Only a length of time
// measured here is carried across, so the two machines' clocks need not agree.
//
// Rounded towards earlier, so a change made just as the restore began is not
// missed. The slack is a few seconds. It can reach a file tar never wrote that
// something else changed in those seconds, or a file from a backup taken in
// those seconds that was changing while it was taken.
func restoreBeganOnNode(nodeNow int64, sinceWriteBegan time.Duration) int64 {
	return nodeNow - int64(math.Ceil(sinceWriteBegan.Seconds()))
}

// otherWriterEvidence is what the node said about the files that differ: who
// else can write each one, when each was last modified, and when this restore
// began writing. Both times are on the node's clock, in seconds.
type otherWriterEvidence struct {
	Writers      map[string][]string
	ModifiedAt   map[string]int64
	RestoreBegan int64
}

// writersOf names every writer that reaches any of these files, each once,
// sorted.
func (evidence otherWriterEvidence) writersOf(files []string) []string {
	named := map[string]bool{}
	for _, indexPath := range files {
		for _, name := range evidence.Writers[indexPath] {
			named[name] = true
		}
	}
	return slices.Sorted(maps.Keys(named))
}

// changedByOtherWriters picks, from the files that differ, the ones another
// running container changed after this restore began writing. In the order
// given. Pure.
func changedByOtherWriters(idx VolIndex, different []string, evidence otherWriterEvidence) []string {
	recorded := recordedModificationTimes(idx)
	var changed []string
	for _, indexPath := range different {
		modifiedAt, known := evidence.ModifiedAt[indexPath]
		if !known || len(evidence.Writers[indexPath]) == 0 {
			continue
		}
		if modifiedAt < evidence.RestoreBegan || modifiedAt == recorded[indexPath] {
			continue
		}
		changed = append(changed, indexPath)
	}
	return changed
}

func recordedModificationTimes(idx VolIndex) map[string]int64 {
	recorded := make(map[string]int64, len(idx.Entries))
	for _, entry := range idx.Entries {
		recorded[entry.Path] = entry.MtimeUnix
	}
	return recorded
}

// gatherOtherWriterEvidence asks the node about the files that differ. The
// probe runs in a read-only sidecar, as the content check itself does.
//
// The time since the restore began writing is read after the probe has
// answered, so it covers the moment the probe read the node's clock.
func gatherOtherWriterEvidence(ctx context.Context, cli *client.Client, targetID string, different []string, writeBegan time.Time) (otherWriterEvidence, error) {
	target, err := cli.ContainerInspect(ctx, targetID)
	if err != nil {
		return otherWriterEvidence{}, err
	}
	containers, err := dockercli.ListContainers(ctx, cli)
	if err != nil {
		return otherWriterEvidence{}, err
	}
	writers := writersByFile(different, mountPointsToMounts(target.Mounts), otherWritersAmong(containers, target.ID))
	asked := filesToAskAfter(different, writers)
	if len(asked) == 0 {
		return otherWriterEvidence{}, nil
	}
	out, err := dockercli.CaptureSidecarRO(ctx, cli, targetID, modificationTimesCommand(asked))
	sinceWriteBegan := time.Since(writeBegan)
	if err != nil {
		return otherWriterEvidence{}, err
	}
	nodeNow, modifiedAt, err := parseModificationTimes(string(out), asked)
	if err != nil {
		return otherWriterEvidence{}, err
	}
	return otherWriterEvidence{
		Writers:      writers,
		ModifiedAt:   modifiedAt,
		RestoreBegan: restoreBeganOnNode(nodeNow, sinceWriteBegan),
	}, nil
}

// setAsideOtherWritersChanges takes out of a verdict's failures the files
// another running container changed after this restore began writing, and says
// which files and which container.
//
// Asks the node nothing when every file matches. When the node cannot be
// asked, nothing is set aside and the verdict stands as it was found.
func (e *Engine) setAsideOtherWritersChanges(ctx context.Context, cli *client.Client, b *store.Backup, targetID string, idx VolIndex, verdict FileVerdict, writeBegan time.Time) FileVerdict {
	if len(verdict.DurableDifferent) == 0 {
		return verdict
	}
	evidence, err := gatherOtherWriterEvidence(ctx, cli, targetID, verdict.DurableDifferent, writeBegan)
	if err != nil {
		e.logf(b.ID, "INFO", "Could not ask whether another container changed the files that differ (%v) — they are counted as they were found", err)
		return verdict
	}
	changed := changedByOtherWriters(idx, verdict.DurableDifferent, evidence)
	if len(changed) == 0 {
		return verdict
	}
	writers := evidence.writersOf(changed)
	e.logf(b.ID, "WARN", "%d restored %s no longer %s this backup and %s not counted against the restore: %s. %s modified after this restore began writing, and %s %s running with the same data mounted read-write. For exactly what this backup held, stop %s and restore again.",
		len(changed), plural(len(changed), "file", "files"), plural(len(changed), "matches", "match"),
		plural(len(changed), "is", "are"), namedTables(changed), plural(len(changed), "It was", "Each was"),
		joinAnd(writers), plural(len(writers), "is", "are"), plural(len(writers), "it", "them"))
	return verdict.withChangedByOtherWriters(changed)
}
