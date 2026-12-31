package backup

import (
	"fmt"
	"io"
	"os"
	"strconv"

	"dockback/internal/dockercli"
)

const (
	octalBase          = 8
	modeBits           = 64
	noFileModeOnRecord = 0
)

// hasItsOwnMember reports a mount whose root is a file the archive carries by
// itself, outside the volume payload (splitFileBinds).
func hasItsOwnMember(volume VolumeRef) bool {
	return volume.Kind == dockercli.MountKindFile && volume.Archive != ""
}

// drillPlan is what a drill puts into its throwaway container, told apart the
// way a restore tells it apart. A drill that took every recorded mount for a
// directory asked for a volume payload a backup of one settings file never
// has, and failed a sound backup for it.
type drillPlan struct {
	directories    []string
	payloadVolumes int
	files          []VolumeRef
}

func planDrill(man *Manifest) drillPlan {
	var plan drillPlan
	for _, volume := range man.Volumes {
		if hasItsOwnMember(volume) {
			plan.files = append(plan.files, volume)
			continue
		}
		plan.payloadVolumes++
		if volume.Destination != "" {
			plan.directories = append(plan.directories, volume.Destination)
		}
	}
	return plan
}

func (plan drillPlan) needsPayload() bool { return plan.payloadVolumes > 0 }

func (plan drillPlan) holdsFileAt(member string) bool {
	for _, file := range plan.files {
		if file.Archive == member {
			return true
		}
	}
	return false
}

// stagedFiles pairs each recorded file with the bytes read from its member.
// missing names the first file whose member the archive did not hold.
func (plan drillPlan) stagedFiles(members map[string][]byte) (staged []dockercli.DrillFile, missing string) {
	for _, file := range plan.files {
		content, held := members[file.Archive]
		if !held {
			return nil, fmt.Sprintf("the manifest lists a file mounted at %s but the archive holds no %s", file.Destination, file.Archive)
		}
		uid, gid, _ := ParseOwnership(file.Owner)
		staged = append(staged, dockercli.DrillFile{
			Destination: file.Destination, Content: content, Mode: recordedFileMode(file.Mode), UID: uid, GID: gid,
		})
	}
	return staged, ""
}

// recordedFileMode reads the octal permission bits a capture recorded. A mode
// that was not recorded is left for the writer's own default.
func recordedFileMode(recorded string) int64 {
	mode, err := strconv.ParseInt(recorded, octalBase, modeBits)
	if err != nil {
		return noFileModeOnRecord
	}
	return mode
}

// readFileMember reads one single-file member, which a capture never writes
// larger than maxBindFileBytes.
func readFileMember(member io.Reader) ([]byte, error) {
	content, err := io.ReadAll(io.LimitReader(member, maxBindFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(content)) > maxBindFileBytes {
		return nil, fmt.Errorf("it is larger than any single file a backup captures")
	}
	return content, nil
}

// openDrillPayload opens the spooled volume payload, or nothing when the
// backup holds only single files.
func openDrillPayload(spooled string) (payload io.Reader, closePayload func(), err error) {
	if spooled == "" {
		return nil, func() {}, nil
	}
	file, err := os.Open(spooled)
	if err != nil {
		return nil, nil, err
	}
	return file, func() { file.Close() }, nil
}
