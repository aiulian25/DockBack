package backup

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// FIX-027. A group snapshot of an application whose services are only
// meaningful together is refused when one of them cannot be prepared. The
// members prepared before it used to be left behind: a backup row saying
// "running" and a work folder, until the next restart.

const (
	atomicNode      = "node1"
	atomicProject   = "edge"
	atomicAnchor    = "fosrl/pangolin:1.0.0"
	ordinaryImage   = "busybox:1.36"
	failingInspect  = `{"message":"no such container"}`
	inspectTemplate = `{"Id":"%ID%","Name":"/%NAME%","State":{"Running":false,"Status":"exited"},"Config":{"Image":"%IMAGE%","Labels":{"com.docker.compose.project":"edge","com.docker.compose.service":"%NAME%"}},"HostConfig":{},"Mounts":[]}`
)

type groupMember struct {
	name, image string
	inspects    bool
}

// groupDaemon is a node holding one compose project. Each member is listed;
// only those marked answer an inspect.
func groupDaemon(t *testing.T, members []groupMember) *dockercli.Registry {
	t.Helper()
	listed := make([]string, 0, len(members))
	for _, member := range members {
		listed = append(listed, `{"Id":"`+member.name+`-id","Names":["/`+member.name+`"],"Image":"`+member.image+`","State":"exited","Labels":{"com.docker.compose.project":"edge","com.docker.compose.service":"`+member.name+`"}}`)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("API-Version", "1.44")
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			_, _ = w.Write([]byte("[" + strings.Join(listed, ",") + "]"))
			return
		}
		for _, member := range members {
			if !strings.HasSuffix(r.URL.Path, "/containers/"+member.name+"-id/json") {
				continue
			}
			if !member.inspects {
				http.Error(w, failingInspect, http.StatusNotFound)
				return
			}
			answer := strings.NewReplacer("%ID%", member.name+"-id", "%NAME%", member.name, "%IMAGE%", member.image).Replace(inspectTemplate)
			_, _ = w.Write([]byte(answer))
			return
		}
		http.Error(w, `{"message":"not served"}`, http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	reg := dockercli.NewRegistry()
	reg.Set(dockercli.NodeConn{ID: atomicNode, Transport: dockercli.TransportTCPProxy, Address: "tcp://" + srv.Listener.Addr().String()})
	return reg
}

func groupEngine(t *testing.T, members []groupMember) *Engine {
	t.Helper()
	e, _, _, _ := lockTestEngine(t)
	e.Reg = groupDaemon(t, members)
	e.WorkDir = t.TempDir()
	return e
}

func rowsByStatus(t *testing.T, st *store.Store) map[string][]*store.Backup {
	t.Helper()
	rows, err := st.ListBackups(atomicNode, 100)
	if err != nil {
		t.Fatal(err)
	}
	byStatus := map[string][]*store.Backup{}
	for _, row := range rows {
		byStatus[row.Status] = append(byStatus[row.Status], row)
	}
	return byStatus
}

func workFoldersIn(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestAnAtomicRefusalLeavesNoMemberRunningAndNoWorkFolder(t *testing.T) {
	failing := map[string][]groupMember{
		"the second of two fails": {
			{name: "a", image: ordinaryImage, inspects: true},
			{name: "z", image: atomicAnchor, inspects: false},
		},
		"the last of three fails": {
			{name: "a", image: ordinaryImage, inspects: true},
			{name: "b", image: atomicAnchor, inspects: true},
			{name: "z", image: ordinaryImage, inspects: false},
		},
	}
	for name, members := range failing {
		e := groupEngine(t, members)
		unrelated := e.WorkDir + "/someone-elses-file"
		if err := os.WriteFile(unrelated, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}

		err := e.BackupStackConsistent(context.Background(), atomicNode, atomicProject, Options{}, nil)

		if err == nil || !strings.Contains(err.Error(), "Refusing to write a snapshot missing one of its members") {
			t.Fatalf("%s: the run must be refused as a whole, got %v", name, err)
		}
		rows := rowsByStatus(t, e.Store)
		if running := rows["running"]; len(running) != 0 {
			t.Errorf("%s: %d member(s) left running, first %s", name, len(running), running[0].TargetName)
		}
		prepared := len(members) - 1
		if failed := rows["failed"]; len(failed) < prepared {
			t.Errorf("%s: each prepared member must be closed as failed, got %d of %d", name, len(failed), prepared)
		}
		for _, row := range rows["failed"] {
			if row.Error == "" {
				t.Errorf("%s: %s was closed without a reason", name, row.TargetName)
			}
		}
		if left := workFoldersIn(t, e.WorkDir); len(left) != 1 || left[0] != "someone-elses-file" {
			t.Errorf("%s: only the unrelated file may remain in the work folder, got %v", name, left)
		}
	}
}
