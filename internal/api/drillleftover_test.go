package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

const (
	idOfWhatADrillLeft          = "left-by-a-drill"
	nameOfWhatADrillLeft        = "dockback-drill-0123456789ab"
	markOfAHelper               = "com.dockback.sidecar"
	listOfNothing               = `[]`
	queryOfAListsFilters        = "filters"
	queryThatTakesVolumes       = "v"
	queryThatNamesAContainer    = "name"
	removalOfWhatADrillLeft     = idOfWhatADrillLeft + " with its volumes"
	pathThatCreatesAContainer   = "/containers/create"
	pathThatStartsAContainer    = "/start"
	pathOfEveryImage            = "/images/"
	pathThatListsImages         = "/images/json"
	endOfAnInspection           = "/json"
	imageOfTheDrill             = "postgres:16"
	engineOfTheDrill            = "postgres"
	answerForTheDrillsImage     = `{"Id":"sha256:image-of-the-drill"}`
	answerForTheDrillsContainer = `{"Id":"` + idOfWhatADrillLeft + `"}`
	// A mutual TLS secret is three PEM parts. This one is refused before anything
	// is dialled.
	secretNoConnectionIsMadeWith = "not a certificate bundle"
	// How long a sweep, which no refresh waits for, is given to be seen.
	timeASweepMayTake = 10 * time.Second
	// How long a sweep that should not have begun is given to show itself.
	timeForAStraySweep = 300 * time.Millisecond
	// A refresh of a stand-in daemon takes milliseconds.
	timeARefreshMayTake = 5 * time.Second
)

// nodeADrillLeftOn stands in for the Docker daemon of a node on which a drill
// left its container running. It answers the inventory of a refresh and the
// list of helpers that a sweep asks for, and keeps how often it was asked for
// its helpers and what it was asked to remove. A drill run against it gets its
// image and its throwaway container, and is refused the container's start,
// which ends the drill.
type nodeADrillLeftOn struct {
	mutex              sync.Mutex
	address            string
	isDown             bool
	holdsTheLeftover   bool
	nameOfWhatItHolds  string
	refusesHelperLists int
	helperLists        int
	refusesRemovals    int
	removalsRefused    int
	removals           []string
	removalsWaitFor    chan struct{}
}

func (node *nodeADrillLeftOn) answer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("API-Version", fakeDockerAPIVersion)
	w.Header().Set("Content-Type", "application/json")
	path := r.URL.Path
	isAList := strings.HasSuffix(path, containerListPath)
	asksForHelpers := isAList && strings.Contains(r.URL.Query().Get(queryOfAListsFilters), markOfAHelper)
	switch {
	case node.down():
		refuse(w, "the node is down")
	case asksForHelpers:
		node.listHelpers(w)
	case isAList:
		node.listEverything(w)
	case r.Method == http.MethodDelete:
		node.remove(w, r)
	case inspectsAnImage(path):
		_, _ = w.Write([]byte(answerForTheDrillsImage))
	case strings.HasSuffix(path, pathThatCreatesAContainer):
		node.createTheDrillsContainer(w, r)
	case strings.HasSuffix(path, pathThatStartsAContainer):
		refuse(w, "the drill is ended here")
	}
}

func inspectsAnImage(path string) bool {
	isOfAnImage := strings.Contains(path, pathOfEveryImage) && strings.HasSuffix(path, endOfAnInspection)
	return isOfAnImage && !strings.HasSuffix(path, pathThatListsImages)
}

func refuse(w http.ResponseWriter, why string) {
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = w.Write([]byte(`{"message":"` + why + `"}`))
}

func (node *nodeADrillLeftOn) down() bool {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	return node.isDown
}

func (node *nodeADrillLeftOn) listHelpers(w http.ResponseWriter) {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	node.helperLists++
	if node.refusesHelperLists > 0 {
		node.refusesHelperLists--
		refuse(w, "the list of helpers is refused")
		return
	}
	_, _ = w.Write([]byte(node.whatItHolds()))
}

func (node *nodeADrillLeftOn) listEverything(w http.ResponseWriter) {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	_, _ = w.Write([]byte(node.whatItHolds()))
}

func (node *nodeADrillLeftOn) whatItHolds() string {
	if !node.holdsTheLeftover {
		return listOfNothing
	}
	return `[{"Id":"` + idOfWhatADrillLeft + `","Names":["/` + node.nameOfWhatItHolds + `"],"State":"running","Labels":{"` + markOfAHelper + `":"1"}}]`
}

// createTheDrillsContainer holds the container under the name the drill gave
// it.
func (node *nodeADrillLeftOn) createTheDrillsContainer(w http.ResponseWriter, r *http.Request) {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	node.holdsTheLeftover = true
	node.nameOfWhatItHolds = r.URL.Query().Get(queryThatNamesAContainer)
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write([]byte(answerForTheDrillsContainer))
}

func (node *nodeADrillLeftOn) remove(w http.ResponseWriter, r *http.Request) {
	node.mutex.Lock()
	waitFor := node.removalsWaitFor
	node.mutex.Unlock()
	if waitFor != nil {
		<-waitFor
	}
	node.mutex.Lock()
	defer node.mutex.Unlock()
	if node.refusesRemovals > 0 {
		node.refusesRemovals--
		node.removalsRefused++
		refuse(w, "the removal is refused")
		return
	}
	node.removals = append(node.removals, removalAskedFor(r))
	node.holdsTheLeftover = false
	w.WriteHeader(http.StatusNoContent)
}

func removalAskedFor(r *http.Request) string {
	id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	if r.URL.Query().Get(queryThatTakesVolumes) != "1" {
		return id + " without its volumes"
	}
	return id + " with its volumes"
}

func (node *nodeADrillLeftOn) removed() []string {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	return slices.Clone(node.removals)
}

func (node *nodeADrillLeftOn) helperListsAsked() int {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	return node.helperLists
}

func (node *nodeADrillLeftOn) removalsItRefused() int {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	return node.removalsRefused
}

func (node *nodeADrillLeftOn) holdsAContainer() bool {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	return node.holdsTheLeftover
}

func (node *nodeADrillLeftOn) goesDown() {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	node.isDown = true
}

func (node *nodeADrillLeftOn) comesBack() {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	node.isDown = false
}

// isLeftAnother puts on the node a drill's container that no drill of this
// process made.
func (node *nodeADrillLeftOn) isLeftAnother() {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	node.holdsTheLeftover = true
	node.nameOfWhatItHolds = nameOfWhatADrillLeft
}

func (node *nodeADrillLeftOn) refusesItsNextListOfHelpers() {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	node.refusesHelperLists = 1
}

func (node *nodeADrillLeftOn) refusesItsNextRemovals(removals int) {
	node.mutex.Lock()
	defer node.mutex.Unlock()
	node.refusesRemovals = removals
}

// holdsItsRemovals makes every removal wait until release is called, or until
// the test is over.
func (node *nodeADrillLeftOn) holdsItsRemovals(t *testing.T) (release func()) {
	waitFor := make(chan struct{})
	node.mutex.Lock()
	node.removalsWaitFor = waitFor
	node.mutex.Unlock()
	var once sync.Once
	release = func() { once.Do(func() { close(waitFor) }) }
	t.Cleanup(release)
	return release
}

func aNodeADrillLeftOn(t *testing.T) *nodeADrillLeftOn {
	t.Helper()
	node := aNodeThatHoldsNothing(t)
	node.isLeftAnother()
	return node
}

func aNodeThatHoldsNothing(t *testing.T) *nodeADrillLeftOn {
	t.Helper()
	node := &nodeADrillLeftOn{}
	daemon := httptest.NewServer(http.HandlerFunc(node.answer))
	t.Cleanup(daemon.Close)
	node.address = "tcp://" + daemon.Listener.Addr().String()
	return node
}

// dockBackWithNodes is a DockBack whose catalog and registry hold those nodes,
// under those ids.
func dockBackWithNodes(t *testing.T, nodes map[string]*nodeADrillLeftOn) *Server {
	t.Helper()
	fleet := newScheduleFleet(t)
	s := fleet.start()
	for id, node := range nodes {
		if err := fleet.store.UpsertNode(&store.Node{ID: id, Name: "node-" + id}); err != nil {
			t.Fatal(err)
		}
		theNodeCanBeConnectedTo(s, id, node)
	}
	return s
}

// aSweptNodeThatHoldsNothing is a DockBack with one node, under the id it
// returns, that has answered its first refresh and been swept for it.
func aSweptNodeThatHoldsNothing(t *testing.T) (s *Server, id string, node *nodeADrillLeftOn) {
	t.Helper()
	id, node = "a", aNodeThatHoldsNothing(t)
	s = dockBackWithNodes(t, map[string]*nodeADrillLeftOn{id: node})
	s.refreshNode(id)
	if !seenInTime(func() bool { return node.helperListsAsked() == 1 }) {
		t.Fatalf("fixture: the node was asked for its helpers %d time(s) at its first answer, want once", node.helperListsAsked())
	}
	return s, id, node
}

// theNodeCanBeConnectedTo also ends the back-off of a node that could not be.
func theNodeCanBeConnectedTo(s *Server, nodeID string, node *nodeADrillLeftOn) {
	s.reg.Set(dockercli.NodeConn{ID: nodeID, Transport: dockercli.TransportTCPProxy, Address: node.address})
}

// theNodeCannotBeConnectedTo stands in for a node whose connection fails where
// it is made, as that of a node reached over SSH does when the node is down.
// Nothing is asked of the node's daemon.
func theNodeCannotBeConnectedTo(s *Server, nodeID string, node *nodeADrillLeftOn) {
	s.reg.Set(dockercli.NodeConn{
		ID:        nodeID,
		Transport: dockercli.TransportMTLS,
		Address:   node.address,
		Secret:    []byte(secretNoConnectionIsMadeWith),
	})
}

// theBackOffHasPassed stands in for the time after which a node that failed is
// asked again.
func theBackOffHasPassed(s *Server, nodeID string) {
	s.reg.RecordHealth(nodeID, nil)
}

// aDrillCannotRemoveItsContainerOn runs a test-restore of a database dump on
// the node. The stand-in refuses the container's start, which ends the drill,
// and then that many removals, of which the drill's own is the first.
func aDrillCannotRemoveItsContainerOn(t *testing.T, s *Server, nodeID string, node *nodeADrillLeftOn, removalsRefused int) {
	t.Helper()
	daemon, err := s.reg.Get(nodeID)
	if err != nil {
		t.Fatal(err)
	}
	node.refusesItsNextRemovals(removalsRefused)
	if _, err := dockercli.VerifyRestoreDB(context.Background(), daemon, imageOfTheDrill, engineOfTheDrill, strings.NewReader("")); err == nil {
		t.Fatal("fixture: the stand-in refuses the container's start, so the drill cannot have passed")
	}
	if !node.holdsAContainer() || node.removalsItRefused() != 1 || len(node.removed()) != 0 {
		t.Fatalf("fixture: the drill should have left its container after one refused removal: holds one %v, refused %d, removed %v",
			node.holdsAContainer(), node.removalsItRefused(), node.removed())
	}
}

// seenInTime polls until reached says so, or until a sweep's time is up.
func seenInTime(reached func() bool) bool {
	deadline := time.Now().Add(timeASweepMayTake)
	for !reached() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(settlePollEvery)
	}
	return true
}

// wantTheLeftoverRemoved waits for the sweep, which no refresh waits for.
func wantTheLeftoverRemoved(t *testing.T, id string, node *nodeADrillLeftOn) {
	t.Helper()
	wantALeftoverRemovedBySweeps(t, id, node, 1)
}

// wantALeftoverRemovedBySweeps waits for that many sweeps of the node to have
// removed a leftover each.
func wantALeftoverRemovedBySweeps(t *testing.T, id string, node *nodeADrillLeftOn, sweeps int) {
	t.Helper()
	seenInTime(func() bool { return len(node.removed()) >= sweeps })
	want := slices.Repeat([]string{removalOfWhatADrillLeft}, sweeps)
	if got := node.removed(); !slices.Equal(got, want) {
		t.Errorf("node %s: removed %v, want %v", id, got, want)
	}
}

// wantTheNodeSeenAsDown fails the test when the refresh did not find the node
// down, since nothing after it would then prove anything.
func wantTheNodeSeenAsDown(t *testing.T, s *Server, id string) {
	t.Helper()
	if seen := s.getStat(id); seen == nil || seen.Reachable {
		t.Fatalf("fixture: the refresh did not find node %s down", id)
	}
}

// A DockBack that is killed in the middle of a drill leaves the drill's
// container running, with a whole copy of the restored data. The first refresh
// of a start is the first time each node answers.
func TestEveryNodeThatAnswersIsSweptForWhatDrillsLeft(t *testing.T) {
	nodes := map[string]*nodeADrillLeftOn{"a": aNodeADrillLeftOn(t), "b": aNodeADrillLeftOn(t)}
	s := dockBackWithNodes(t, nodes)

	s.refreshAll()

	for id, node := range nodes {
		wantTheLeftoverRemoved(t, id, node)
	}
}

// A node that was down when DockBack started was passed over once, and nothing
// came back to it: its leftover stayed until a backup ran on it, or until
// DockBack started again.
func TestANodeThatIsDownAtTheStartIsSweptOnceItAnswers(t *testing.T) {
	down, up := aNodeADrillLeftOn(t), aNodeADrillLeftOn(t)
	down.goesDown()
	s := dockBackWithNodes(t, map[string]*nodeADrillLeftOn{"a": down, "b": up})

	s.refreshAll()

	wantTheLeftoverRemoved(t, "b", up)
	if asked, removed := down.helperListsAsked(), down.removed(); asked != 0 || len(removed) != 0 {
		t.Fatalf("the node that is down was asked for its helpers %d time(s), and to remove %v", asked, removed)
	}

	down.comesBack()
	theBackOffHasPassed(s, "a")
	s.refreshAll()

	wantTheLeftoverRemoved(t, "a", down)
}

// A list of helpers at every refresh would be one more request to every node,
// every few seconds. A drill's container that appears on a node that goes on
// answering, and that no drill of this process left, is not gone for.
func TestANodeThatGoesOnAnsweringIsSweptOnce(t *testing.T) {
	node := aNodeADrillLeftOn(t)
	s := dockBackWithNodes(t, map[string]*nodeADrillLeftOn{"a": node})
	s.refreshNode("a")
	wantTheLeftoverRemoved(t, "a", node)
	node.isLeftAnother()

	s.refreshNode("a")
	s.refreshNode("a")
	time.Sleep(timeForAStraySweep)

	if asked := node.helperListsAsked(); asked != 1 {
		t.Errorf("the node was asked for its helpers %d time(s), want once", asked)
	}
	if removed := node.removed(); len(removed) != 1 {
		t.Errorf("removed %v, want only what the first sweep removed", removed)
	}
}

// A drill whose node drops out cannot remove its own container. The node was
// swept when it first answered, and was not swept again when it was back: the
// container stayed until a backup ran on the node, or until DockBack started
// again.
func TestANodeThatDroppedOutIsSweptAgainWhenItAnswers(t *testing.T) {
	node := aNodeADrillLeftOn(t)
	s := dockBackWithNodes(t, map[string]*nodeADrillLeftOn{"a": node})
	s.refreshNode("a")
	wantTheLeftoverRemoved(t, "a", node)

	node.goesDown()
	s.refreshNode("a")
	wantTheNodeSeenAsDown(t, s, "a")
	node.isLeftAnother()
	node.comesBack()
	theBackOffHasPassed(s, "a")
	s.refreshNode("a")

	wantALeftoverRemovedBySweeps(t, "a", node, 2)
}

// The refresh finds a node down in two places: where the connection is made,
// and where the inventory is asked for.
func TestANodeThatCouldNotBeConnectedToIsSweptAgainWhenItAnswers(t *testing.T) {
	node := aNodeADrillLeftOn(t)
	s := dockBackWithNodes(t, map[string]*nodeADrillLeftOn{"a": node})
	s.refreshNode("a")
	wantTheLeftoverRemoved(t, "a", node)

	theNodeCannotBeConnectedTo(s, "a", node)
	s.refreshNode("a")
	wantTheNodeSeenAsDown(t, s, "a")
	node.isLeftAnother()
	theNodeCanBeConnectedTo(s, "a", node)
	s.refreshNode("a")

	wantALeftoverRemovedBySweeps(t, "a", node, 2)
}

// A node that came back is swept for that return, and not at every refresh
// after it.
func TestANodeThatCameBackIsSweptOnceForThatReturn(t *testing.T) {
	node := aNodeADrillLeftOn(t)
	s := dockBackWithNodes(t, map[string]*nodeADrillLeftOn{"a": node})
	s.refreshNode("a")
	wantTheLeftoverRemoved(t, "a", node)
	node.goesDown()
	s.refreshNode("a")
	node.isLeftAnother()
	node.comesBack()
	theBackOffHasPassed(s, "a")
	s.refreshNode("a")
	wantALeftoverRemovedBySweeps(t, "a", node, 2)
	node.isLeftAnother()

	s.refreshNode("a")
	s.refreshNode("a")
	time.Sleep(timeForAStraySweep)

	if asked := node.helperListsAsked(); asked != 2 {
		t.Errorf("the node was asked for its helpers %d time(s), want once at the start and once for its return", asked)
	}
	if removed := node.removed(); len(removed) != 2 {
		t.Errorf("removed %v, want only what the two sweeps removed", removed)
	}
}

// A drill's own removal of its container can fail on a node that the refresh
// never finds down: the node is away for less than the refresh sees, or the
// request hangs on a connection that a drop broke. The node had been swept
// already, and nothing came for the container before the next backup on the
// node, or the next start.
func TestANodeOnWhichADrillLeftItsContainerIsSweptAtItsNextRefresh(t *testing.T) {
	s, id, node := aSweptNodeThatHoldsNothing(t)
	aDrillCannotRemoveItsContainerOn(t, s, id, node, 1)

	s.refreshNode(id)

	wantTheLeftoverRemoved(t, id, node)
}

// The sweep is owed once for a container that a drill left. One that the
// daemon refuses to remove a second time is not gone for at every refresh.
func TestAContainerTheSweepCouldNotRemoveEitherIsNotGoneForAtEveryRefresh(t *testing.T) {
	s, id, node := aSweptNodeThatHoldsNothing(t)
	aDrillCannotRemoveItsContainerOn(t, s, id, node, 2)
	s.refreshNode(id)
	if !seenInTime(func() bool { return node.removalsItRefused() == 2 }) {
		t.Fatalf("fixture: %d removal(s) were refused, want the drill's and the sweep's", node.removalsItRefused())
	}

	s.refreshNode(id)
	s.refreshNode(id)
	time.Sleep(timeForAStraySweep)

	if asked := node.helperListsAsked(); asked != 2 {
		t.Errorf("the node was asked for its helpers %d time(s), want once at the start and once for what the drill left", asked)
	}
	if removed := node.removed(); len(removed) != 0 {
		t.Errorf("removed %v, want nothing: every removal was refused", removed)
	}
}

// A node can answer the refresh and fail the list of its helpers. It does not
// count as swept.
func TestANodeThatCouldNotListItsHelpersIsSweptTheNextTimeItAnswers(t *testing.T) {
	node := aNodeADrillLeftOn(t)
	node.refusesItsNextListOfHelpers()
	s := dockBackWithNodes(t, map[string]*nodeADrillLeftOn{"a": node})

	s.refreshNode("a")
	if !seenInTime(func() bool { return node.helperListsAsked() == 1 }) {
		t.Fatalf("fixture: the node was asked for its helpers %d time(s), want the one that is refused", node.helperListsAsked())
	}
	if removed := node.removed(); len(removed) != 0 {
		t.Fatalf("fixture: the list was refused, and %v was removed", removed)
	}

	seenInTime(func() bool {
		s.refreshNode("a")
		return len(node.removed()) > 0
	})
	wantTheLeftoverRemoved(t, "a", node)
}

// Removing a running container takes as long as stopping it does, and a refresh
// holds one of the few slots that all the nodes share.
func TestTheRefreshDoesNotWaitForTheSweep(t *testing.T) {
	node := aNodeADrillLeftOn(t)
	release := node.holdsItsRemovals(t)
	s := dockBackWithNodes(t, map[string]*nodeADrillLeftOn{"a": node})

	refreshed := make(chan struct{})
	go func() {
		defer close(refreshed)
		s.refreshNode("a")
	}()

	select {
	case <-refreshed:
	case <-time.After(timeARefreshMayTake):
		t.Fatal("the refresh is waiting for the leftover to be removed")
	}
	if removed := node.removed(); len(removed) != 0 {
		t.Fatalf("fixture: the removal was to wait, and %v was removed", removed)
	}
	release()
	wantTheLeftoverRemoved(t, "a", node)
}
