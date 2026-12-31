package dockercli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/client"
)

const (
	nameOfADrillThatIsGone  = "dockback-drill-0123456789ab"
	nameTheDaemonMakesUp    = "quirky_turing"
	nameOfAnOrdinaryHelper  = "nice_hellman"
	idOfTheListedContainer  = "listed-container-id"
	idOfTheDrillsContainer  = "drill-container-id"
	stateCreated            = "created"
	stateRunning            = "running"
	stateExited             = "exited"
	stateDead               = "dead"
	engineOfTheDatabase     = "postgres"
	imageOfTheDatabase      = "postgres:16"
	pathThatListsContainers = "/containers/json"
	pathThatListsNetworks   = "/networks"
	noNetworks              = "[]"
	pathThatCreatesOne      = "/containers/create"
	pathThatStartsOne       = "/start"
	pathOfEveryContainer    = "/containers/"
)

// heldContainer is a container on a stand-in daemon.
type heldContainer struct {
	id, name, state string
	labels          map[string]string
	created         int64
}

// removal is one container the stand-in daemon was asked to remove.
type removal struct {
	id          string
	withVolumes bool
}

// nodeDaemon stands in for a node's Docker daemon. It answers a container list
// the way the daemon does, by label and by state, and keeps what it was asked to
// remove. A drill run against it gets its image and its throwaway container, and
// is refused its next step, which ends the drill there.
type nodeDaemon struct {
	t                    *testing.T
	client               *client.Client
	mutex                sync.Mutex
	containers           []heldContainer
	removals             []removal
	nameTheDrillAskedFor string
	refusesNextRemoval   bool
	// atTheDrillsNextStep runs once the drill's container exists and the drill
	// asks for whatever comes next: a helper, or the container's start.
	atTheDrillsNextStep func()
}

func aHelper(name, state string) heldContainer {
	return heldContainer{id: idOfTheListedContainer, name: name, state: state, labels: sidecarLabels(), created: time.Now().Add(-2 * time.Hour).Unix()}
}

func aNodeThatHolds(t *testing.T, containers ...heldContainer) *nodeDaemon {
	t.Helper()
	node := &nodeDaemon{t: t, containers: containers}
	daemon := httptest.NewServer(http.HandlerFunc(node.answer))
	t.Cleanup(daemon.Close)
	daemonClient, err := client.NewClientWithOpts(client.WithHost("tcp://"+daemon.Listener.Addr().String()), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { daemonClient.Close() })
	node.client = daemonClient
	return node
}

func (node *nodeDaemon) answer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("API-Version", apiVersionOfTheDaemon)
	w.Header().Set("Content-Type", "application/json")
	path := r.URL.Path
	isAnImage := strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json")
	switch {
	case strings.HasSuffix(path, pingOfTheDaemon):
	case isAnImage:
		_, _ = w.Write([]byte(`{"Id":"sha256:image-of-the-drill"}`))
	case strings.HasSuffix(path, pathThatListsContainers):
		node.list(w, r)
	case strings.HasSuffix(path, pathThatListsNetworks):
		_, _ = w.Write([]byte(noNetworks))
	case r.Method == http.MethodDelete && strings.Contains(path, pathOfEveryContainer):
		node.remove(w, r)
	case strings.HasSuffix(path, pathThatCreatesOne) && !node.holdsTheDrillsContainer():
		node.createTheDrillsContainer(w, r)
	case strings.HasSuffix(path, pathThatStartsOne):
		node.setStateOfTheDrillsContainer(stateRunning)
		node.endTheDrillHere(w)
	default:
		node.endTheDrillHere(w)
	}
}

func (node *nodeDaemon) endTheDrillHere(w http.ResponseWriter) {
	if node.atTheDrillsNextStep != nil {
		node.atTheDrillsNextStep()
	}
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = w.Write([]byte(`{"message":"the drill is ended here"}`))
}

// list answers by label and by state, as the daemon does.
func (node *nodeDaemon) list(w http.ResponseWriter, r *http.Request) {
	asked := map[string]map[string]bool{}
	if filters := r.URL.Query().Get("filters"); filters != "" {
		if err := json.Unmarshal([]byte(filters), &asked); err != nil {
			node.t.Errorf("the list's filters do not read as filters: %v", err)
		}
	}
	node.mutex.Lock()
	defer node.mutex.Unlock()
	listed := []map[string]any{}
	for _, held := range node.containers {
		if carriesEvery(held.labels, asked["label"]) && isInOneOf(held.state, asked["status"]) {
			listed = append(listed, map[string]any{"Id": held.id, "Names": []string{"/" + held.name}, "State": held.state, "Labels": held.labels, "Created": held.created})
		}
	}
	_ = json.NewEncoder(w).Encode(listed)
}

func carriesEvery(labels map[string]string, asked map[string]bool) bool {
	for pair := range asked {
		key, value, _ := strings.Cut(pair, "=")
		if labels[key] != value {
			return false
		}
	}
	return true
}

func isInOneOf(state string, asked map[string]bool) bool {
	return len(asked) == 0 || asked[state]
}

func (node *nodeDaemon) remove(w http.ResponseWriter, r *http.Request) {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	if node.refusesNextRemoval {
		node.refusesNextRemoval = false
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"the removal is refused"}`))
		return
	}
	id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	node.removals = append(node.removals, removal{id: id, withVolumes: r.URL.Query().Get("v") == "1"})
	node.containers = slices.DeleteFunc(node.containers, func(held heldContainer) bool { return held.id == id })
	w.WriteHeader(http.StatusNoContent)
}

func (node *nodeDaemon) holdsTheDrillsContainer() bool {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	return slices.ContainsFunc(node.containers, func(held heldContainer) bool { return held.id == idOfTheDrillsContainer })
}

func (node *nodeDaemon) createTheDrillsContainer(w http.ResponseWriter, r *http.Request) {
	var asked struct{ Labels map[string]string }
	if err := json.NewDecoder(r.Body).Decode(&asked); err != nil {
		node.t.Errorf("the drill's create request does not read as one: %v", err)
	}
	node.mutex.Lock()
	node.nameTheDrillAskedFor = r.URL.Query().Get("name")
	name := node.nameTheDrillAskedFor
	if name == "" {
		name = nameTheDaemonMakesUp
	}
	node.containers = append(node.containers, heldContainer{id: idOfTheDrillsContainer, name: name, state: stateCreated, labels: asked.Labels})
	node.mutex.Unlock()
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write([]byte(`{"Id":"` + idOfTheDrillsContainer + `"}`))
}

func (node *nodeDaemon) setStateOfTheDrillsContainer(state string) {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	for index := range node.containers {
		if node.containers[index].id == idOfTheDrillsContainer {
			node.containers[index].state = state
		}
	}
}

func (node *nodeDaemon) removed() []removal {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	return slices.Clone(node.removals)
}

// sweepLeftovers is what the start of every backup on the node does.
func (node *nodeDaemon) sweepLeftovers() int {
	node.t.Helper()
	removed, err := RemoveOrphanSidecars(context.Background(), node.client)
	if err != nil {
		node.t.Errorf("the sweep of leftovers failed: %v", err)
	}
	return removed
}

// A drill's container that DockBack was killed before removing stays. A running
// one was never looked at, and a stopped one was removed without the volumes its
// copy of the data was restored into.
func TestADrillsLeftoverIsRemovedWithItsVolumesWhateverItsState(t *testing.T) {
	for _, state := range []string{stateRunning, stateCreated, stateExited, stateDead} {
		t.Run(state, func(t *testing.T) {
			node := aNodeThatHolds(t, aHelper(nameOfADrillThatIsGone, state))

			removed := node.sweepLeftovers()

			want := []removal{{id: idOfTheListedContainer, withVolumes: true}}
			if got := node.removed(); !slices.Equal(got, want) {
				t.Errorf("removed %+v, want the drill's container with its volumes: %+v", got, want)
			}
			if removed != 1 {
				t.Errorf("the sweep says it removed %d, want 1", removed)
			}
		})
	}
}

// A helper that is running belongs to a backup that is under way.
func TestAHelperThatIsNoDrillsIsRemovedOnlyOnceItHasStopped(t *testing.T) {
	t.Run(stateRunning, func(t *testing.T) {
		node := aNodeThatHolds(t, aHelper(nameOfAnOrdinaryHelper, stateRunning))

		removed := node.sweepLeftovers()

		if got := node.removed(); len(got) != 0 || removed != 0 {
			t.Errorf("a running helper was removed: %+v (the sweep says %d)", got, removed)
		}
	})
	for _, state := range []string{stateCreated, stateExited, stateDead} {
		t.Run(state, func(t *testing.T) {
			node := aNodeThatHolds(t, aHelper(nameOfAnOrdinaryHelper, state))

			removed := node.sweepLeftovers()

			want := []removal{{id: idOfTheListedContainer, withVolumes: false}}
			if got := node.removed(); !slices.Equal(got, want) || removed != 1 {
				t.Errorf("removed %+v (the sweep says %d), want the helper and no volumes: %+v", got, removed, want)
			}
		})
	}
}

func TestOrphanSweepLeavesAFreshHelperBelongingToAConcurrentOperation(t *testing.T) {
	for _, state := range []string{stateCreated, stateExited} {
		t.Run(state, func(t *testing.T) {
			helper := aHelper(nameOfAnOrdinaryHelper, state)
			helper.created = time.Now().Unix()
			node := aNodeThatHolds(t, helper)
			if removed := node.sweepLeftovers(); removed != 0 || len(node.removed()) != 0 {
				t.Fatal("the sweep removed a helper from a concurrent operation")
			}
		})
	}
}

// A container of the operator's own may be named the way a drill names its
// container. It does not carry the helper mark, and it is not DockBack's to
// remove.
func TestAContainerWithoutTheHelperMarkIsNeverRemoved(t *testing.T) {
	for _, state := range []string{stateRunning, stateExited} {
		t.Run(state, func(t *testing.T) {
			operatorsOwn := heldContainer{id: idOfTheListedContainer, name: nameOfADrillThatIsGone, state: state}
			node := aNodeThatHolds(t, operatorsOwn)

			removed := node.sweepLeftovers()

			if got := node.removed(); len(got) != 0 || removed != 0 {
				t.Errorf("a container of the operator's own was removed: %+v (the sweep says %d)", got, removed)
			}
		})
	}
}

// aBackupBeginsDuringTheDrill has the sweep that the start of a backup does run in
// the middle of the node's next drill, and returns what that sweep removed.
func (node *nodeDaemon) aBackupBeginsDuringTheDrill() *[]removal {
	removedDuringTheDrill := &[]removal{}
	node.atTheDrillsNextStep = func() {
		node.sweepLeftovers()
		*removedDuringTheDrill = node.removed()
	}
	return removedDuringTheDrill
}

// runAVolumeDrill runs a drill of an application's volumes against the node.
func (node *nodeDaemon) runAVolumeDrill() {
	node.t.Helper()
	_, _, err := VerifyRestoreVolumes(context.Background(), node.client, imageTheDrillBoots, nil, nil, strings.NewReader(""), nil)
	if err == nil {
		node.t.Fatal("fixture: the stand-in daemon refuses the drill's next step, so the drill cannot have passed")
	}
	if !node.holdsTheDrillsContainer() && len(node.removed()) == 0 {
		node.t.Fatalf("fixture: the drill's container was never created: %v", err)
	}
}

// runADatabaseDrill runs a test-restore of a database dump against the node.
func (node *nodeDaemon) runADatabaseDrill() {
	node.t.Helper()
	_, err := VerifyRestoreDB(context.Background(), node.client, imageOfTheDatabase, engineOfTheDatabase, strings.NewReader(""))
	if err == nil {
		node.t.Fatal("fixture: the stand-in daemon refuses the container's start, so the drill cannot have passed")
	}
}

// A drill's container exists, not yet started, for as long as the data is being
// extracted into it. A backup that began on the node meanwhile swept it away as
// a leftover.
func TestABackupThatBeginsDuringAVolumeDrillLeavesItsContainer(t *testing.T) {
	node := aNodeThatHolds(t)
	removedDuringTheDrill := node.aBackupBeginsDuringTheDrill()

	node.runAVolumeDrill()

	if len(*removedDuringTheDrill) != 0 {
		t.Errorf("the sweep removed the container of a drill that was under way: %+v", *removedDuringTheDrill)
	}
	want := []removal{{id: idOfTheDrillsContainer, withVolumes: true}}
	if got := node.removed(); !slices.Equal(got, want) {
		t.Errorf("after the drill, removed %+v, want the drill's own removal: %+v", got, want)
	}
}

func TestABackupThatBeginsDuringADatabaseDrillLeavesItsContainer(t *testing.T) {
	node := aNodeThatHolds(t)
	removedDuringTheDrill := node.aBackupBeginsDuringTheDrill()

	node.runADatabaseDrill()

	if len(*removedDuringTheDrill) != 0 {
		t.Errorf("the sweep removed the container of a drill that was under way: %+v", *removedDuringTheDrill)
	}
	want := []removal{{id: idOfTheDrillsContainer, withVolumes: true}}
	if got := node.removed(); !slices.Equal(got, want) {
		t.Errorf("after the drill, removed %+v, want the drill's own removal: %+v", got, want)
	}
}

// The throwaway database of a test-restore had no name of its own, so nothing
// could tell one that was left running from a helper of a backup under way.
func TestADatabaseDrillNamesItsContainerAsADrills(t *testing.T) {
	node := aNodeThatHolds(t)

	node.runADatabaseDrill()

	if !IsDrillContainerName(node.nameTheDrillAskedFor) {
		t.Errorf("the database drill named its container %q, which is not a drill's name", node.nameTheDrillAskedFor)
	}
}

// A drill whose own removal failed is over all the same. Its container is a
// leftover from then on, and the next sweep takes it.
func TestAContainerADrillCouldNotRemoveIsTakenByTheNextSweep(t *testing.T) {
	node := aNodeThatHolds(t)
	node.refusesNextRemoval = true
	node.runAVolumeDrill()
	if left := node.removed(); len(left) != 0 {
		t.Fatalf("fixture: the drill's own removal should have been refused, and removed %+v", left)
	}

	removed := node.sweepLeftovers()

	want := []removal{{id: idOfTheDrillsContainer, withVolumes: true}}
	if got := node.removed(); !slices.Equal(got, want) || removed != 1 {
		t.Errorf("removed %+v (the sweep says %d), want the drill's container with its volumes: %+v", got, removed, want)
	}
}
