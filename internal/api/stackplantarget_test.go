package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dockback/internal/backup"
	"dockback/internal/dockercli"
	"dockback/internal/store"
)

func TestStackRestorePlanJudgesTheSelectedTarget(t *testing.T) {
	s := stackKeyServer(t)
	mkStackMember(t, s, "member", "n1", "blog", "app", "blog-app")
	if err := s.store.UpsertNode(&store.Node{ID: "n2", Name: "destination", Transport: "socket"}); err != nil {
		t.Fatal(err)
	}
	b, _ := s.store.GetBackup("member")
	var man backup.Manifest
	if err := json.Unmarshal([]byte(b.ManifestJSON), &man); err != nil {
		t.Fatal(err)
	}
	man.Requires = &backup.HostRequirements{Devices: []string{"/dev/dri/renderD128"}}
	man.SelectionBytes = 4 << 30
	mb, _ := json.Marshal(man)
	b.ManifestJSON = string(mb)
	if err := s.store.UpdateBackup(b); err != nil {
		t.Fatal(err)
	}
	// Only a local HTTP stand-in is used. No Docker daemon or helper is touched.
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", "1.44")
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/info") {
			_, _ = w.Write([]byte(`{"LoggingDriver":"json-file"}`))
		}
	}))
	t.Cleanup(daemon.Close)
	s.reg = dockercli.NewRegistry()
	s.reg.Set(dockercli.NodeConn{ID: "n2", Transport: dockercli.TransportTCPProxy, Address: "tcp://" + daemon.Listener.Addr().String()})
	s.machines = newMachineCache()
	s.machines.entries["n2"] = &machineEntry{info: &dockercli.MachineInfo{Devices: []string{"/dev/null"}}, at: time.Now()}
	s.fsUsage = newFSUsageCache()
	s.fsUsage.entries["n1\x00/srv/data"] = fsUsageEntry{usage: dockercli.FSUsage{Filesystem: "source-disk", FreeBytes: 100 << 30, TotalBytes: 200 << 30}, at: time.Now()}
	s.fsUsage.entries["n2\x00/srv/data"] = fsUsageEntry{usage: dockercli.FSUsage{Filesystem: "destination-disk", FreeBytes: 1 << 30, TotalBytes: 10 << 30}, at: time.Now()}

	for _, target := range []string{"n2", "", "n1"} {
		t.Run("target="+target, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/plan?host_base_dir=/srv/data&target_node="+target, nil)
			r.SetPathValue("id", "n1")
			r.SetPathValue("project", "blog")
			rec := httptest.NewRecorder()
			s.handleStackRestorePlan(rec, r)
			if rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			var got struct {
				Services []backup.StackPlanEntry `json:"services"`
				Capacity *backup.RestoreCapacity `json:"capacity"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if len(got.Services) != 1 || got.Capacity == nil {
				t.Fatalf("missing plan evidence: %s", rec.Body.String())
			}
			if target == "n2" {
				if len(got.Services[0].MissingDevices) != 1 || !strings.Contains(strings.Join(got.Services[0].Portability, ";"), "destination") {
					t.Fatalf("target requirements were not checked: %+v", got.Services[0])
				}
				if got.Capacity.Filesystem != "destination-disk" || !got.Capacity.Refuse {
					t.Fatalf("capacity did not describe the target: %+v", got.Capacity)
				}
			} else if len(got.Services[0].Portability) != 0 || got.Capacity.Filesystem != "source-disk" || got.Capacity.Refuse {
				t.Fatalf("same-host behavior changed: %+v %+v", got.Services[0], got.Capacity)
			}
		})
	}
}

func TestStackRestorePlanRejectsAnUnknownTarget(t *testing.T) {
	s := stackKeyServer(t)
	r := httptest.NewRequest(http.MethodGet, "/plan?target_node=absent", nil)
	r.SetPathValue("id", "n1")
	r.SetPathValue("project", "blog")
	rec := httptest.NewRecorder()
	s.handleStackRestorePlan(rec, r)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "target node not found") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

func TestStackRestoreKeepsTheClientExecutionID(t *testing.T) {
	s := stackKeyServer(t)
	s.bcast = newBroadcaster(32)
	s.reg = dockercli.NewRegistry()
	channel, _ := s.bcast.subscribe()
	defer s.bcast.unsubscribe(channel)
	// No backups exist, so this stops at catalog selection before any daemon
	// access. Its persisted failed outcome must still identify this request.
	rec := postStackRestore(s, `{"execution_id":"`+clientExecutionID+`"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	deadline := time.After(3 * time.Second)
	for {
		select {
		case message := <-channel:
			if message.event != "run.done" {
				continue
			}
			var event runDoneEvent
			if err := json.Unmarshal([]byte(message.data), &event); err != nil {
				t.Fatal(err)
			}
			if event.ExecutionID != clientExecutionID {
				t.Fatalf("request identity was lost: %+v", event)
			}
			if _, err := s.store.GetRestoreExecution("stack:blog", clientExecutionID); err != nil {
				t.Fatalf("the client cannot retrieve its own result: %v", err)
			}
			return
		case <-deadline:
			t.Fatal("stack restore did not publish an outcome")
		}
	}
}
