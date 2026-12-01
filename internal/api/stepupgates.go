package api

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"

	"dockback/internal/backup"
	"dockback/internal/dockercli"
)

// Fresh proof for the actions that hand a container over (SEC-001 to SEC-003).
//
// A signed-in session is enough to look and to run backups. It is not enough to
// store commands DockBack will run inside a container, to choose the helper image
// that is started against every container's data, to accept a helper image that
// changed, or to stop a container's restores from asking for the password. Each of
// those asks for the password (and code) again, like revealing the key does, so a
// browser left signed in or a copied cookie stops short of the containers.

// savedSettingFields decodes a stored per-container setting, leaving out every
// field that is empty. Two values with the same fields run the same commands, so
// saving a form unchanged, or clearing one that was already empty, is no change.
func savedSettingFields(encoded string) map[string]any {
	fields := map[string]any{}
	if err := json.Unmarshal([]byte(encoded), &fields); err != nil {
		return map[string]any{}
	}
	for name, value := range fields {
		if isEmptyField(value) {
			delete(fields, name)
		}
	}
	return fields
}

func isEmptyField(value any) bool {
	switch typed := value.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(typed) == ""
	case []any:
		return len(typed) == 0
	}
	return false
}

// addsOrChangesCommands reports whether replacing current with proposed gives
// DockBack something new to run. Clearing commands needs no proof: it only takes
// power away.
func addsOrChangesCommands(current, proposed string) bool {
	proposedFields := savedSettingFields(proposed)
	if len(proposedFields) == 0 {
		return false
	}
	return !reflect.DeepEqual(savedSettingFields(current), proposedFields)
}

// freshProofForCommands gates a save of commands that run inside a container
// (backup hooks, an export profile). It returns true when the save may go ahead;
// on false it has already answered.
func (s *Server) freshProofForCommands(w http.ResponseWriter, r *http.Request, credentials stepUpBody, settingKey, proposed string) bool {
	current, _ := s.store.GetSetting(settingKey, "")
	if !addsOrChangesCommands(current, proposed) {
		return true
	}
	return s.requireFreshAuth(w, r, credentials)
}

// presetRunSignature is everything about a preset that decides what runs and
// where: the images it matches, its folder, its commands and its user. Its name and
// id are labels, and changing those changes nothing in a container.
func presetRunSignature(preset backup.ExportPreset) string {
	fields := []string{strings.ToLower(preset.Match), preset.Dir, preset.ExportCmd, preset.ImportCmd, preset.VerifyCmd, preset.User}
	for i := range fields {
		fields[i] = strings.TrimSpace(fields[i])
	}
	return strings.Join(fields, "\x00")
}

// presetsAddOrChange reports whether proposed holds a preset that can drive a
// backup and is not already in current exactly as it stands. Removing presets, and
// renaming them, takes no power and needs no proof.
func presetsAddOrChange(current, proposed []backup.ExportPreset) bool {
	known := make(map[string]bool, len(current))
	for _, preset := range current {
		known[presetRunSignature(preset)] = true
	}
	for _, preset := range proposed {
		if preset.Complete() && !known[presetRunSignature(preset)] {
			return true
		}
	}
	return false
}

// freshProofForPresets gates a save of the preset library (ADV-01). A preset is
// not something an operator applies: it supplies the export commands of every
// container whose image name contains its match text, so saving one is saving
// commands for all of them. It returns true when the save may go ahead; on false it
// has already answered.
func (s *Server) freshProofForPresets(w http.ResponseWriter, r *http.Request, credentials stepUpBody, proposed []backup.ExportPreset) bool {
	if !presetsAddOrChange(s.loadExportPresets(), proposed) {
		return true
	}
	return s.requireFreshAuth(w, r, credentials)
}

// helperImageSettingKey names the image started against containers' volumes.
const helperImageSettingKey = "backup.sidecar_image"

// helperImageChange reports whether a settings save would change the helper image.
// The settings form sends the field with every save, so only a different value
// counts.
func helperImageChange(req map[string]string) bool {
	proposed, present := req[helperImageSettingKey]
	proposed = strings.TrimSpace(proposed)
	if !present || proposed == "" {
		return false
	}
	return proposed != dockercli.SidecarImage()
}

// tripwireSettingKey switches mass-change detection, which is what places a hold.
const tripwireSettingKey = "tripwire.enabled"

// turnsTripwireOff reports whether a settings save would switch mass-change
// detection off while it is on. Deleting backups asks for nothing, by the owner's
// choice, so the hold is what stands between a signed-in session and a container's
// clean generations: the two ways to take it away ask for the password (ADV-02).
func (s *Server) turnsTripwireOff(req map[string]string) bool {
	proposed, present := req[tripwireSettingKey]
	if !present || proposed != "false" {
		return false
	}
	current, _ := s.store.GetSetting(tripwireSettingKey, "true")
	return current != "false"
}

// restoreProtectedWith resolves whether a container's restores would ask for the
// password if it were marked critical and write-only as given: the operator's
// recorded choice when there is one, otherwise what those two marks imply.
func (s *Server) restoreProtectedWith(nodeID, name string, critical, requireWriteOnly bool) bool {
	if require, recorded := s.explicitRestoreStepUp(nodeID, name); recorded {
		return require
	}
	return critical || requireWriteOnly
}

// isCriticalDB reports whether the container is marked as a critical database.
func (s *Server) isCriticalDB(nodeID, name string) bool {
	_, critical := s.loadCriticalDBs()[critKey(nodeID, name)]
	return critical
}

// freshProofToUnprotectRestores gates a change that would leave a protected
// container's restores unprotected. Protection that only an intruder's own session
// has to switch off protects against accidents and nothing else. It returns true
// when the change may go ahead; on false it has already answered.
func (s *Server) freshProofToUnprotectRestores(w http.ResponseWriter, r *http.Request, credentials stepUpBody, nodeID, name string, protectedAfter bool) bool {
	if protectedAfter || !s.restoreStepUpRequired(nodeID, name) {
		return true
	}
	return s.requireFreshAuth(w, r, credentials)
}

// containerIdentity is what a container's saved settings are keyed by and judged
// on: its name, which survives a recreate, and the image it runs.
type containerIdentity struct {
	Name  string
	Image string
}

// identifyContainer asks the node which container an id names. The handlers that
// gate a change on what is already saved for a container all resolve it here, so
// they can be run, and their gates tested, without a Docker daemon behind them
// (ADV-07): a Server built with containerLookup set answers from that instead.
func (s *Server) identifyContainer(ctx context.Context, nodeID, containerID string) (containerIdentity, error) {
	if s.containerLookup != nil {
		return s.containerLookup(ctx, nodeID, containerID)
	}
	cli, err := s.reg.Get(nodeID)
	if err != nil {
		return containerIdentity{}, err
	}
	detail, err := dockercli.InspectContainer(ctx, cli, containerID)
	if err != nil {
		return containerIdentity{}, err
	}
	return containerIdentity{Name: detail.Name, Image: detail.Image}, nil
}
