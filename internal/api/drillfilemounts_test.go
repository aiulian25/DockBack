package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dockback/internal/backup"
	"dockback/internal/dockercli"
	"dockback/internal/storage"
	"dockback/internal/store"
)

const (
	fileDrillNode        = "n1"
	fileDrillKeySize     = 32
	fileDrillMember      = "config/bind-files/0"
	fileDrillStagedAs    = "bind-files/0"
	fileDrillMountedAt   = "/config/app.yml"
	fileDrillWaitsFor    = 10 * time.Second
	fileDrillPollsEvery  = 20 * time.Millisecond
	fileDrillAlertsRead  = 20
	saysFilePutInPlace   = "1 single-file mount(s) put in place"
	saysDrillFailedTitle = "Restore drill FAILED"
)

// fileDrillServer is a server whose engine can pack and open real archives and
// whose one node is the stand-in daemon a drill of single files can boot on.
func fileDrillServer(t *testing.T) (*Server, *dockercli.TestOnlyDrillDaemon) {
	t.Helper()
	catalog := testStore(t)
	destination, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, fileDrillKeySize)
	for i := range key {
		key[i] = byte(i + 1)
	}
	daemon := dockercli.TestOnlyStartDrillDaemon(t)
	registry := dockercli.NewRegistry()
	registry.Set(dockercli.NodeConn{ID: fileDrillNode, Transport: dockercli.TransportTCPProxy, Address: daemon.Address})
	t.Cleanup(func() { registry.Remove(fileDrillNode) })
	engine := &backup.Engine{
		Store: catalog, Storage: destination, Reg: registry, Key: key, KeyFP: backup.KeyFingerprint(key),
		WorkDir: t.TempDir(), Log: func(string, string, string) {},
	}
	return &Server{store: catalog, engine: engine}, daemon
}

// settingsFileBackup is a sound backup of one settings file, or, without its
// member, one whose archive lacks the file its manifest records.
func settingsFileBackup(t *testing.T, s *Server, id string, withItsMember bool) *store.Backup {
	t.Helper()
	manifest := &backup.Manifest{
		BackupID: id, NodeID: fileDrillNode, TargetName: "app", Image: "example-app:1",
		Volumes: []backup.VolumeRef{{
			Destination: fileDrillMountedAt, Type: "bind", Source: "/srv/app/app.yml",
			Kind: dockercli.MountKindFile, Archive: fileDrillMember, Owner: "1000:1000", Mode: "600",
		}},
	}
	members := map[string][]byte{"inspect.json": []byte("{}")}
	if withItsMember {
		members[fileDrillStagedAs] = []byte("listen: 8080\n")
	}
	packed, err := backup.TestOnlyPackedBackup(s.engine, manifest, members)
	if err != nil {
		t.Fatal(err)
	}
	return packed
}

func drillAlerts(t *testing.T, s *Server) []string {
	t.Helper()
	s.outbound.Wait()
	alerts, err := s.store.ListAlerts(false, fileDrillAlertsRead, 0)
	if err != nil {
		t.Fatal(err)
	}
	var titles []string
	for _, alert := range alerts {
		if strings.Contains(alert.Title, saysDrillFailedTitle) {
			titles = append(titles, alert.Title)
		}
	}
	return titles
}

func awaitDrill(t *testing.T, s *Server, id string) *store.Drill {
	t.Helper()
	deadline := time.Now().Add(fileDrillWaitsFor)
	for time.Now().Before(deadline) {
		if recorded, err := s.store.GetDrill(id); err == nil {
			return recorded
		}
		time.Sleep(fileDrillPollsEvery)
	}
	t.Fatalf("no drill of %s was recorded", id)
	return nil
}

func requirePassedWithoutAlert(t *testing.T, s *Server, recorded *store.Drill) {
	t.Helper()
	if !recorded.OK || !strings.Contains(recorded.Detail, saysFilePutInPlace) {
		t.Errorf("the drill of a sound one-file backup was recorded as ok=%v: %s", recorded.OK, recorded.Detail)
	}
	if raised := drillAlerts(t, s); len(raised) != 0 {
		t.Errorf("a critical alert was raised for a sound backup: %v", raised)
	}
}

// LIFE-G: the scheduled sweep recorded a failed drill and raised a critical
// alert for a sound backup that holds one settings file.
func TestTheSweepPassesABackupOfOneSettingsFile(t *testing.T) {
	s, daemon := fileDrillServer(t)
	if err := s.store.SetSetting(drillIntervalKey, "1"); err != nil {
		t.Fatal(err)
	}
	packed := settingsFileBackup(t, s, "fileonly0001", true)

	s.drillTick()

	requirePassedWithoutAlert(t, s, awaitDrill(t, s, packed.ID))
	if !daemon.Removed() {
		t.Errorf("the sweep left its throwaway container")
	}
}

func TestADrillOnRequestPassesABackupOfOneSettingsFile(t *testing.T) {
	s, daemon := fileDrillServer(t)
	packed := settingsFileBackup(t, s, "fileonly0002", true)
	request := httptest.NewRequest(http.MethodPost, "/api/backups/"+packed.ID+"/drill", nil)
	request.SetPathValue("id", packed.ID)
	answer := httptest.NewRecorder()

	s.handleDrillBackup(answer, request)

	if answer.Code != http.StatusAccepted {
		t.Fatalf("the drill was not accepted: %d %s", answer.Code, answer.Body.String())
	}
	requirePassedWithoutAlert(t, s, awaitDrill(t, s, packed.ID))
	if !daemon.Removed() {
		t.Errorf("the drill left its throwaway container")
	}
}

// The control: a backup whose archive lacks the file it records is still a
// failed drill and still an alert, and it is refused before any container.
func TestADrillStillFailsABackupWhoseSettingsFileIsMissing(t *testing.T) {
	s, daemon := fileDrillServer(t)
	if err := s.store.SetSetting(drillIntervalKey, "1"); err != nil {
		t.Fatal(err)
	}
	packed := settingsFileBackup(t, s, "nomember0001", false)

	s.drillTick()

	recorded := awaitDrill(t, s, packed.ID)
	if recorded.OK || !strings.Contains(recorded.Detail, fileDrillMountedAt) {
		t.Errorf("recorded as ok=%v: %s", recorded.OK, recorded.Detail)
	}
	if raised := drillAlerts(t, s); len(raised) != 1 {
		t.Errorf("alerts raised for the failed drill: %v", raised)
	}
	if daemon.Created() != 0 {
		t.Errorf("a container was created for a backup that cannot be restored whole")
	}
}
