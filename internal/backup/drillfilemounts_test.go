package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"dockback/internal/dockercli"
)

const (
	drillNode             = "n1"
	settingsFileMountedAt = "/config/app.yml"
	settingsFileMember    = bindFileArchivePrefix + "0"
	settingsFileStagedAs  = bindFileWorkDir + "/0"
	settingsFileContent   = "listen: 8080\n"
	settingsFileOwner     = "1000:1001"
	settingsFileMode      = "600"
	dataFolderMountedAt   = "/data"
	saysNoVolumePayload   = "holds no volumes.tar"
	saysBooted            = "app booted and exited cleanly in isolation"
	saysFilesPutInPlace   = "1 single-file mount(s) put in place"
)

func settingsFileMount() VolumeRef {
	return VolumeRef{
		Destination: settingsFileMountedAt, Type: "bind", Source: "/srv/app/app.yml",
		Kind: dockercli.MountKindFile, Archive: settingsFileMember, Owner: settingsFileOwner, Mode: settingsFileMode,
	}
}

func dataFolderMount() VolumeRef {
	return VolumeRef{Destination: dataFolderMountedAt, Type: "volume", Name: "data"}
}

func volumePayload(t *testing.T) []byte {
	t.Helper()
	var payload bytes.Buffer
	members := tar.NewWriter(&payload)
	body := []byte("kept")
	if err := members.WriteHeader(&tar.Header{Name: "data/kept.txt", Mode: 0o644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := members.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := members.Close(); err != nil {
		t.Fatal(err)
	}
	return payload.Bytes()
}

// drilled packs a backup with these mounts and members, runs a drill of it
// against the stand-in daemon, and returns what the drill said and the daemon saw.
func drilled(t *testing.T, id string, mounts []VolumeRef, members map[string][]byte) (passed bool, summary string, daemon *dockercli.TestOnlyDrillDaemon) {
	t.Helper()
	e := synthEngine(t)
	daemon = dockercli.TestOnlyStartDrillDaemon(t)
	e.Reg = dockercli.NewRegistry()
	e.Reg.Set(dockercli.NodeConn{ID: drillNode, Transport: dockercli.TransportTCPProxy, Address: daemon.Address})
	t.Cleanup(func() { e.Reg.Remove(drillNode) })
	man := &Manifest{BackupID: id, NodeID: drillNode, TargetName: "app", Image: "example-app:1", Volumes: mounts}
	packed, err := TestOnlyPackedBackup(e, man, members)
	if err != nil {
		t.Fatal(err)
	}
	passed, summary = e.DrillBackup(context.Background(), packed)
	return passed, summary, daemon
}

// LIFE-G: a sound backup of one settings file has its own member and no volume
// payload. The drill asked for the payload and failed the backup, which records
// a failed drill and raises a critical alert.
func TestADrillOfABackupThatHoldsOnlyASettingsFilePasses(t *testing.T) {
	passed, summary, daemon := drilled(t, "fileonly0001", []VolumeRef{settingsFileMount()},
		map[string][]byte{settingsFileStagedAs: []byte(settingsFileContent)})

	if !passed {
		t.Fatalf("a sound backup of one file failed its drill: %s", summary)
	}
	if strings.Contains(summary, saysNoVolumePayload) {
		t.Errorf("the drill asked for a volume payload: %s", summary)
	}
	if !strings.Contains(summary, saysBooted) || !strings.Contains(summary, saysFilesPutInPlace) {
		t.Errorf("the summary does not say what was restored and booted: %s", summary)
	}
	if volumes := daemon.CreatedVolumes(); len(volumes) != 0 {
		t.Errorf("the drill asked for throwaway volumes at %v, and the backup holds no folder", volumes)
	}
	want := []dockercli.TestOnlyStagedFile{{Path: settingsFileMountedAt, Content: settingsFileContent, Mode: 0o600, UID: 1000, GID: 1001}}
	if staged := daemon.StagedFiles(); fmt.Sprint(staged) != fmt.Sprint(want) {
		t.Errorf("the file was put in place as %+v, not %+v", staged, want)
	}
	if !daemon.Started() || !daemon.Removed() {
		t.Errorf("started: %v, removed afterwards: %v", daemon.Started(), daemon.Removed())
	}
}

func TestADrillOfAFolderAndAFileGivesAVolumeToTheFolderOnly(t *testing.T) {
	passed, summary, daemon := drilled(t, "mixed0000001", []VolumeRef{dataFolderMount(), settingsFileMount()},
		map[string][]byte{"volumes.tar": volumePayload(t), settingsFileStagedAs: []byte(settingsFileContent)})

	// The stand-in daemon has no helper container to extract a payload with, so
	// the drill ends there: what it asked for before that is what is checked.
	if passed || !strings.Contains(summary, "failed to extract") {
		t.Fatalf("fixture: the drill should end at the extraction the stand-in refuses: %v %s", passed, summary)
	}
	if volumes := daemon.CreatedVolumes(); fmt.Sprint(volumes) != fmt.Sprint([]string{dataFolderMountedAt}) {
		t.Errorf("throwaway volumes were asked for at %v, not at the folder alone", volumes)
	}
	if !daemon.Removed() {
		t.Errorf("the throwaway container was left behind")
	}
}

func TestADrillNamesASettingsFileTheArchiveDoesNotHold(t *testing.T) {
	passed, summary, daemon := drilled(t, "nomember0001", []VolumeRef{dataFolderMount(), settingsFileMount()},
		map[string][]byte{"volumes.tar": volumePayload(t)})

	if passed {
		t.Fatalf("a backup whose recorded file is missing passed its drill: %s", summary)
	}
	if !strings.Contains(summary, settingsFileMountedAt) || !strings.Contains(summary, settingsFileMember) {
		t.Errorf("the failure does not name the file and its member: %s", summary)
	}
	if daemon.Created() != 0 {
		t.Errorf("a container was created for a backup that cannot be restored whole")
	}
}

func TestADrillOfFoldersOnlyStillNeedsTheVolumePayload(t *testing.T) {
	passed, summary, daemon := drilled(t, "foldersonly1", []VolumeRef{dataFolderMount()}, map[string][]byte{"volumes.tar": volumePayload(t)})
	if passed || !strings.Contains(summary, "failed to extract") {
		t.Fatalf("fixture: the drill should end at the extraction the stand-in refuses: %v %s", passed, summary)
	}
	if volumes := daemon.CreatedVolumes(); fmt.Sprint(volumes) != fmt.Sprint([]string{dataFolderMountedAt}) {
		t.Errorf("throwaway volumes were asked for at %v", volumes)
	}
	if staged := daemon.StagedFiles(); len(staged) != 0 {
		t.Errorf("files were staged for a backup that records none: %+v", staged)
	}

	passed, summary, daemon = drilled(t, "nopayload001", []VolumeRef{dataFolderMount()}, map[string][]byte{"inspect.json": []byte("{}")})
	if passed || !strings.Contains(summary, saysNoVolumePayload) {
		t.Errorf("a folder with no payload in the archive must still fail the drill: %v %s", passed, summary)
	}
	if daemon.Created() != 0 {
		t.Errorf("a container was created although the payload is missing")
	}
}

func TestTheDrillPlanFollowsTheRestoresOwnSplit(t *testing.T) {
	legacyFile := VolumeRef{Destination: "/legacy.conf", Type: "bind", Kind: dockercli.MountKindFile}
	man := &Manifest{Volumes: []VolumeRef{dataFolderMount(), settingsFileMount(), legacyFile}}
	plan := planDrill(man)

	if fmt.Sprint(plan.directories) != fmt.Sprint([]string{dataFolderMountedAt, "/legacy.conf"}) {
		t.Errorf("payload destinations: %v", plan.directories)
	}
	if len(plan.files) != 1 || plan.files[0].Destination != settingsFileMountedAt {
		t.Errorf("files with their own member: %+v", plan.files)
	}
	if restored := fileBinds(man); len(restored) != len(plan.files) || restored[0].Archive != plan.files[0].Archive {
		t.Errorf("the restore writes back %+v and the drill stages %+v", restored, plan.files)
	}
	if !plan.holdsFileAt(settingsFileMember) || plan.holdsFileAt(bindFileArchivePrefix+"7") {
		t.Errorf("the plan does not know which members are its files")
	}
}
