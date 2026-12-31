package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"dockback/internal/dockercli"
)

const (
	chosenMembersNode    = "n1"
	chosenMembersProject = "shop"
	chosenMembersImage   = "example-app:1"
	chosenMembersImageID = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	recoveredIDPrefix    = "recovered-"
)

// recordingDaemon recreates and starts whatever it is asked for, in memory, and
// remembers the name of every container it created.
type recordingDaemon struct {
	mutex   sync.Mutex
	created []string
	running map[string]bool
}

func (daemon *recordingDaemon) createdNames() []string {
	daemon.mutex.Lock()
	defer daemon.mutex.Unlock()
	names := append([]string(nil), daemon.created...)
	sort.Strings(names)
	return names
}

func (daemon *recordingDaemon) wasCreated(name string) bool {
	for _, created := range daemon.created {
		if created == name {
			return true
		}
	}
	return false
}

func (daemon *recordingDaemon) answer(w http.ResponseWriter, r *http.Request) {
	daemon.mutex.Lock()
	defer daemon.mutex.Unlock()
	w.Header().Set("API-Version", "1.44")
	w.Header().Set("Content-Type", "application/json")
	config := map[string]any{"Image": chosenMembersImage, "Env": []string{}, "Labels": map[string]string{}}
	hostConfig := map[string]any{"NetworkMode": "none"}
	parts := strings.Split(strings.TrimSuffix(r.URL.Path, "/"), "/")
	last := parts[len(parts)-1]
	recovered := ""
	for _, part := range parts {
		if name, isRecovered := strings.CutPrefix(part, recoveredIDPrefix); isRecovered && daemon.wasCreated(name) {
			recovered = name
		}
	}
	switch {
	case last == "_ping":
	case strings.Contains(r.URL.Path, "/images/") && last == "json":
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": chosenMembersImageID, "Config": map[string]any{}})
	case strings.HasSuffix(r.URL.Path, "/containers/json"):
		list := []map[string]any{}
		for _, name := range daemon.created {
			list = append(list, map[string]any{"Id": recoveredIDPrefix + name, "Names": []string{"/" + name}})
		}
		_ = json.NewEncoder(w).Encode(list)
	case strings.HasSuffix(r.URL.Path, "/containers/create"):
		name := r.URL.Query().Get("name")
		daemon.created = append(daemon.created, name)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"` + recoveredIDPrefix + name + `"}`))
	case recovered != "" && last == "start":
		daemon.running[recovered] = true
		w.WriteHeader(http.StatusNoContent)
	case recovered != "" && last == "stop":
		daemon.running[recovered] = false
		w.WriteHeader(http.StatusNoContent)
	case recovered != "" && last == "json":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id": recoveredIDPrefix + recovered, "Name": "/" + recovered, "Image": chosenMembersImageID,
			"Config": config, "HostConfig": hostConfig, "State": map[string]any{"Running": daemon.running[recovered]},
		})
	case last == "info":
		_, _ = w.Write([]byte(`{}`))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not present in the stand-in daemon"}`))
	}
}

// stackOfTwo is a stack with two members that do not depend on each other, each
// with one backup of its configuration, on a node that is the recording daemon.
func stackOfTwo(t *testing.T, members ...string) (*Engine, *recordingDaemon) {
	t.Helper()
	e := synthEngine(t)
	daemon := &recordingDaemon{running: map[string]bool{}}
	server := httptest.NewServer(http.HandlerFunc(daemon.answer))
	t.Cleanup(server.Close)
	e.Reg = dockercli.NewRegistry()
	e.Reg.Set(dockercli.NodeConn{ID: chosenMembersNode, Transport: dockercli.TransportTCPProxy, Address: "tcp://" + server.Listener.Addr().String()})
	t.Cleanup(func() { e.Reg.Remove(chosenMembersNode) })

	for _, member := range members {
		inspect, err := json.Marshal(map[string]any{
			"Id": "old-" + member, "Name": "/" + member, "Image": chosenMembersImageID,
			"Config":     map[string]any{"Image": chosenMembersImage, "Env": []string{}, "Labels": map[string]string{}},
			"HostConfig": map[string]any{"NetworkMode": "none"},
		})
		if err != nil {
			t.Fatal(err)
		}
		compose := fmt.Sprintf("services:\n  %s:\n    image: %s\n", member, chosenMembersImage)
		man := &Manifest{
			BackupID: member + "-backup", NodeID: chosenMembersNode, ContainerID: "old-" + member, TargetName: member,
			Stack: chosenMembersProject, Service: member, Image: chosenMembersImage,
		}
		packed, err := TestOnlyPackedBackup(e, man, map[string][]byte{"inspect.json": inspect, "docker-compose.yml": []byte(compose)})
		if err != nil {
			t.Fatal(err)
		}
		packed.Verified = "verified"
		if err := e.Store.UpdateBackup(packed); err != nil {
			t.Fatal(err)
		}
	}
	return e, daemon
}

// TEST-C: the old test compared the lengths of two empty slices and never
// restored anything, so a restore that took "no selection" for "no member"
// would have passed it. These go through RestoreStack itself.
func TestAStackRestoreWithNoSelectionRecreatesEveryMember(t *testing.T) {
	selections := map[string][]string{"no selection given": nil, "an empty selection": {}}
	for what, selection := range selections {
		t.Run(what, func(t *testing.T) {
			e, daemon := stackOfTwo(t, "catalog", "search")
			err := e.RestoreStack(context.Background(), chosenMembersNode, chosenMembersNode, chosenMembersProject, StackRestoreOptions{Recreate: true, Services: selection})
			if err != nil {
				t.Fatalf("the stack restore failed: %v", err)
			}
			if created := daemon.createdNames(); fmt.Sprint(created) != fmt.Sprint([]string{"catalog", "search"}) {
				t.Errorf("the restore recreated %v, not both members", created)
			}
		})
	}
}

func TestAStackRestoreOfOneSelectedMemberLeavesTheOtherAlone(t *testing.T) {
	e, daemon := stackOfTwo(t, "catalog", "search")
	err := e.RestoreStack(context.Background(), chosenMembersNode, chosenMembersNode, chosenMembersProject, StackRestoreOptions{Recreate: true, Services: []string{"search"}})
	if err != nil {
		t.Fatalf("the stack restore failed: %v", err)
	}
	if created := daemon.createdNames(); fmt.Sprint(created) != fmt.Sprint([]string{"search"}) {
		t.Errorf("the restore recreated %v, not the selected member alone", created)
	}
}
