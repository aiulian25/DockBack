package backup

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// FIX-076. A restore writes nothing until it knows the target's state: whether
// it exists (so a safety snapshot is owed), whether that snapshot restores, and
// whether the container that owns the data is stopped. "No answer" is refused.

// answer is one reply of the scripted daemon to an inspect of the target.
type answer struct {
	status int
	body   string
}

var (
	inspectUnanswered   = answer{http.StatusInternalServerError, `{"message":"daemon is busy"}`}
	inspectGone         = answer{http.StatusNotFound, `{"message":"No such container: target-container"}`}
	inspectRunning      = answer{http.StatusOK, `{"Id":"target-container","State":{"Running":true}}`}
	inspectStopped      = answer{http.StatusOK, `{"Id":"target-container","State":{"Running":false}}`}
	inspectWithoutState = answer{http.StatusOK, `{"Id":"target-container"}`}
)

// scriptedDaemon answers each inspect of the target with the next scripted
// answer, repeating the last, and records every other call it is sent: a write
// to the host starts with one.
type scriptedDaemon struct {
	inspects []answer
	asked    int
	writes   []string
}

func (d *scriptedDaemon) client(t *testing.T) *client.Client {
	t.Helper()
	c, err := client.NewClientWithOpts(client.WithHost(d.address(t)), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// registry is a node registry whose node is this daemon.
func (d *scriptedDaemon) registry(t *testing.T, nodeID string) *dockercli.Registry {
	t.Helper()
	reg := dockercli.NewRegistry()
	reg.Set(dockercli.NodeConn{ID: nodeID, Transport: dockercli.TransportTCPProxy, Address: d.address(t)})
	t.Cleanup(func() { reg.Remove(nodeID) })
	return reg
}

// address starts the daemon and returns where it listens.
func (d *scriptedDaemon) address(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", "1.44")
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/containers/"+targetContainerID+"/json") {
			reply := d.inspects[min(d.asked, len(d.inspects)-1)]
			d.asked++
			w.WriteHeader(reply.status)
			_, _ = w.Write([]byte(reply.body))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/_ping") || strings.HasSuffix(r.URL.Path, "/version") {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		d.writes = append(d.writes, r.Method+" "+r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/containers/create") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"the scripted daemon creates nothing"}`))
			return
		}
		if strings.Contains(r.URL.Path, "/images/") {
			_, _ = w.Write([]byte(`{"Id":"sha256:sidecar"}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return "tcp://" + srv.Listener.Addr().String()
}

func TestTheWriterStateIsKnownOrRefused(t *testing.T) {
	inState := func(state *types.ContainerState) types.ContainerJSON {
		return types.ContainerJSON{ContainerJSONBase: &types.ContainerJSONBase{State: state}}
	}
	gone := errdefs.NotFound(errors.New("No such container: web"))
	cases := map[string]struct {
		inspected types.ContainerJSON
		inspect   error
		running   bool
		refused   bool
	}{
		"running":                   {inspected: inState(&types.ContainerState{Running: true}), running: true},
		"stopped":                   {inspected: inState(&types.ContainerState{})},
		"gone, so nothing writes":   {inspect: gone},
		"the daemon did not answer": {inspect: errors.New("context deadline exceeded"), refused: true},
		"an answer with no state":   {inspected: inState(nil), refused: true},
		"an empty answer":           {refused: true},
	}
	for name, tc := range cases {
		running, err := knownWriterState(tc.inspected, tc.inspect, "web")
		if running != tc.running || (err != nil) != tc.refused {
			t.Errorf("%s: running=%v err=%v, want running=%v refused=%v", name, running, err, tc.running, tc.refused)
		}
		if err != nil && !strings.Contains(err.Error(), "web") {
			t.Errorf("%s: the refusal must name the container: %v", name, err)
		}
	}
}

// One failed inspect, with every later call answering: the state is unknown at
// the moment that matters, so no file is written and nothing is stopped.
func TestFileBindsAreNotWrittenUnderAContainerOfUnknownState(t *testing.T) {
	for name, first := range map[string]answer{"the daemon did not answer": inspectUnanswered, "an answer with no state": inspectWithoutState} {
		t.Run(name, func(t *testing.T) {
			e, b, man := fileBindBackup(t)
			daemon := &scriptedDaemon{inspects: []answer{first, inspectStopped}}

			touched, err := e.putBackFileBinds(context.Background(), daemon.client(t), b, man, RestoreOptions{TargetID: targetContainerID}, liveConfigMounting(t, recordedKeyPath))

			if err == nil || touched {
				t.Fatalf("an unknown state must fail before anything is touched: touched=%v err=%v", touched, err)
			}
			if len(daemon.writes) != 0 {
				t.Errorf("the daemon was asked to change something: %v", daemon.writes)
			}
		})
	}
}

func TestFileBindsAreWrittenForAStoppedOrAbsentContainer(t *testing.T) {
	for name, state := range map[string]answer{"stopped": inspectStopped, "absent": inspectGone} {
		t.Run(name, func(t *testing.T) {
			e, b, man := fileBindBackup(t)
			daemon := &scriptedDaemon{inspects: []answer{state}}

			_, _ = e.putBackFileBinds(context.Background(), daemon.client(t), b, man, RestoreOptions{TargetID: targetContainerID}, liveConfigMounting(t, recordedKeyPath))

			if !slicesContainSuffix(daemon.writes, "/containers/create") {
				t.Errorf("the file bind write was never started: %v", daemon.writes)
			}
			if slicesContainSuffix(daemon.writes, "/stop") {
				t.Errorf("nothing was running, so nothing is stopped: %v", daemon.writes)
			}
		})
	}
}

func TestVolumeDataIsNotExtractedUnderAContainerOfUnknownState(t *testing.T) {
	for name, first := range map[string]answer{"the daemon did not answer": inspectUnanswered, "an answer with no state": inspectWithoutState} {
		t.Run(name, func(t *testing.T) {
			e, b, man := fileBindBackup(t)
			daemon := &scriptedDaemon{inspects: []answer{first, inspectRunning}}

			err := e.restoreFiles(context.Background(), daemon.client(t), b, man, RestoreOptions{TargetID: targetContainerID, Volumes: true})

			if err == nil || !strings.Contains(err.Error(), "is running") {
				t.Fatalf("an unknown state must refuse the data restore, got %v", err)
			}
			if len(daemon.writes) != 0 {
				t.Errorf("no stop, removal or extraction may be requested: %v", daemon.writes)
			}
		})
	}
}

func TestATargetIsPresentAbsentOrUnknown(t *testing.T) {
	cases := map[string]struct {
		reply   answer
		present bool
		refused bool
	}{
		"there":                     {reply: inspectRunning, present: true},
		"gone":                      {reply: inspectGone},
		"the daemon did not answer": {reply: inspectUnanswered, refused: true},
	}
	for name, tc := range cases {
		daemon := &scriptedDaemon{inspects: []answer{tc.reply, inspectRunning}}
		present, err := targetPresent(context.Background(), daemon.client(t), targetContainerID, "web")
		if present != tc.present || (err != nil) != tc.refused {
			t.Errorf("%s: present=%v err=%v, want present=%v refused=%v", name, present, err, tc.present, tc.refused)
		}
	}
}

func TestASafetySnapshotMustHaveVerified(t *testing.T) {
	e := synthEngine(t)
	for id, verdict := range map[string]string{"verified-snap": verifiedOK, "failed-snap": verifiedFailed, "unjudged-snap": ""} {
		row := &store.Backup{ID: id, NodeID: "n1", TargetName: "app", Status: "success", Verified: verdict}
		if err := e.Store.CreateBackup(row); err != nil {
			t.Fatal(err)
		}
		if err := e.Store.UpdateBackup(row); err != nil {
			t.Fatal(err)
		}
	}

	if err := e.requireUsableSnapshot("verified-snap"); err != nil {
		t.Errorf("a verified snapshot is a way back: %v", err)
	}
	for _, id := range []string{"failed-snap", "unjudged-snap", "never-stored"} {
		if err := e.requireUsableSnapshot(id); err == nil || !strings.Contains(err.Error(), "abort") {
			t.Errorf("%s must refuse the overwrite, got %v", id, err)
		}
	}
}

func slicesContainSuffix(calls []string, suffix string) bool {
	for _, call := range calls {
		if strings.HasSuffix(call, suffix) {
			return true
		}
	}
	return false
}
