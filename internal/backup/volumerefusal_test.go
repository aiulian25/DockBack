package backup

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// FIX-061. A volume the restore could not make or match as recorded stops the
// restore before anything is created, mounted or written. It used to be a
// warning, after which the standalone path asked for a plain volume of the same
// name and extracted into it.

const (
	refusedVolume   = "app_data"
	refusalNode     = "n1"
	refusalSays     = "cannot be used as recorded"
	otherDriverBody = `{"Name":"app_data","Driver":"rclone","Options":{"type":"nfs","device":":/export/app"}}`
	busyBody        = `{"message":"daemon is busy"}`
	noVolumeBody    = `{"message":"no such volume"}`
)

// volumeNode is a node that answers a volume inspect one way and records every
// request that would change it.
type volumeNode struct {
	inspectStatus int
	inspectBody   string
	changes       []string
}

func (n *volumeNode) engine(t *testing.T) *Engine {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", "1.44")
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/volumes/"+refusedVolume) {
			w.WriteHeader(n.inspectStatus)
			_, _ = w.Write([]byte(n.inspectBody))
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			n.changes = append(n.changes, r.Method+" "+r.URL.Path)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	e := synthEngine(t)
	e.Reg = dockercli.NewRegistry()
	e.Reg.Set(dockercli.NodeConn{ID: refusalNode, Transport: dockercli.TransportTCPProxy, Address: "tcp://" + srv.Listener.Addr().String()})
	return e
}

func volumeBackup(t *testing.T, e *Engine, recorded VolumeRef) *store.Backup {
	t.Helper()
	b := &store.Backup{ID: "vol0001", NodeID: refusalNode, TargetName: volumeTargetPrefix + refusedVolume, Status: "success",
		ManifestJSON: mustJSON(Manifest{BackupID: "vol0001", Volumes: []VolumeRef{recorded}})}
	if err := e.Store.CreateBackup(b); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func nfsVolume() VolumeRef {
	return VolumeRef{Type: "volume", Name: refusedVolume, Driver: "local", Options: map[string]string{"type": "nfs", "device": ":/export/app"}}
}

func TestAStandaloneVolumeRestoreStopsAtARefusedVolume(t *testing.T) {
	withheld := nfsVolume()
	withheld.Options, _ = dockercli.RedactVolumeOptions(map[string]string{"type": "cifs", "o": "username=backup,password=fixture-only"})
	cases := map[string]struct {
		node     volumeNode
		recorded VolumeRef
	}{
		"it exists on another driver":       {volumeNode{inspectStatus: http.StatusOK, inspectBody: otherDriverBody}, nfsVolume()},
		"the node did not say if it exists": {volumeNode{inspectStatus: http.StatusInternalServerError, inspectBody: busyBody}, nfsVolume()},
		"its credential was withheld":       {volumeNode{inspectStatus: http.StatusNotFound, inspectBody: noVolumeBody}, withheld},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := tc.node.engine(t)
			b := volumeBackup(t, e, tc.recorded)

			err := e.restoreVolumeOnly(context.Background(), b, RestoreOptions{NodeID: refusalNode})

			if err == nil || !strings.Contains(err.Error(), refusalSays) || !strings.Contains(err.Error(), refusedVolume) {
				t.Fatalf("the restore must stop and name the volume, got %v", err)
			}
			if len(tc.node.changes) != 0 {
				t.Errorf("the node was asked to change something after the refusal: %v", tc.node.changes)
			}
		})
	}
}

// A backup from before volume drivers were recorded restores as it always did:
// nothing is recorded, so nothing can be refused.
func TestAStandaloneVolumeRestoreOfAnOldBackupIsNotRefused(t *testing.T) {
	node := volumeNode{inspectStatus: http.StatusOK, inspectBody: otherDriverBody}
	e := node.engine(t)
	b := volumeBackup(t, e, VolumeRef{Type: "volume", Name: refusedVolume})

	err := e.restoreVolumeOnly(context.Background(), b, RestoreOptions{NodeID: refusalNode})

	if err != nil && strings.Contains(err.Error(), refusalSays) {
		t.Errorf("a backup that recorded no driver or options must not be refused for them: %v", err)
	}
}

func TestAContainerRestoreStopsAtARefusedVolume(t *testing.T) {
	node := volumeNode{inspectStatus: http.StatusOK, inspectBody: otherDriverBody}
	e := node.engine(t)
	cli, err := e.Reg.Get(refusalNode)
	if err != nil {
		t.Fatal(err)
	}
	b := &store.Backup{ID: "ctr0001", TargetName: "app"}
	man := &Manifest{Volumes: []VolumeRef{nfsVolume()}}

	err = e.requireRecordedVolumes(context.Background(), cli, b, man, "")

	if err == nil || !strings.Contains(err.Error(), "app was not restored") || !strings.Contains(err.Error(), "rclone") {
		t.Fatalf("the refusal must name the container and say what differs, got %v", err)
	}
	if len(node.changes) != 0 {
		t.Errorf("nothing may be created for a refused volume: %v", node.changes)
	}
}
