package backup

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/docker/docker/api/types"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// SP-6, on the restore's side: a backup made before helpers were kept from the
// Docker socket may hold a folder the socket lies in. A restore leaves that
// part out, says so, and does not look for it afterwards.

const (
	volumeOfTheAgent       = "agent_data"
	whereTheAgentsDataLies = "/data"
	hostsRunFolder         = "/var/run"
	whereTheRunFolderLies  = "/host/run"
	folderInsideIt         = "/srv/agent/state"
	whereTheInnerOneLies   = "/host/run/agent"
	socketOfTheDaemon      = "/var/run/docker.sock"
	databaseOfTheAgent     = "/data/agent.db"
	databaseInTheRunFolder = "/host/run/state.db"
	databaseInTheInnerOne  = "/host/run/agent/inner.db"
	backupOfTheAgent       = "backup-of-the-agent"
	nameOfTheAgent         = "agent"
	nodeOfTheAgent         = "node-of-the-agent"

	certificateOfTheAgent     = "/data/tls/agent.pem"
	certificateInTheRunFolder = "/host/run/tls/host.pem"
	fileInTheRunFolder        = "host/run/app.pid"
	removedFromTheAgentsData  = "data/old.db"
	removedFromTheRunFolder   = "host/run/docker.pid"
	removedFromTheInnerOne    = "host/run/agent/old.key"
	removedBesideTheRunFolder = "host/runner/file"
	replacedInTheRunFolder    = "host/run/lock"
	replacedInTheAgentsData   = "data/cache"
	pingOfTheDaemon           = "/_ping"
	questionAboutTheAgent     = "/containers/" + nameOfTheAgent + "/json"
	refusalOfAnythingElse     = `{"message":"nothing else is to be asked"}`
	failureOfTheQuestion      = "reading what the target mounts"

	describesTheAgent = true
	describesNothing  = false
	keepWhatIsThere   = true
)

// aBackupThatHoldsTheRunFolder is the manifest of a backup that archived the
// host's /var/run like any other bind, with a folder of the agent's own
// mounted inside it.
func aBackupThatHoldsTheRunFolder() *Manifest {
	runFolder := VolumeRef{Type: "bind", Source: hostsRunFolder, Destination: whereTheRunFolderLies}
	innerFolder := VolumeRef{Type: "bind", Source: folderInsideIt, Destination: whereTheInnerOneLies, NestedIn: whereTheRunFolderLies}
	return &Manifest{
		Volumes: []VolumeRef{
			{Type: "volume", Name: volumeOfTheAgent, Destination: whereTheAgentsDataLies},
			runFolder,
			innerFolder,
		},
		MountedBinds: []VolumeRef{runFolder, innerFolder},
		SQLiteDumps: []SQLiteRef{
			{Source: databaseOfTheAgent}, {Source: databaseInTheRunFolder}, {Source: databaseInTheInnerOne},
		},
		Certificates: []CertRef{{Path: certificateOfTheAgent}, {Path: certificateInTheRunFolder}},
	}
}

// mountsOfTheAgentNow are the mounts of the container the backup is restored
// into: the same ones, and the Docker socket, of which the backup holds
// nothing.
func mountsOfTheAgentNow() []types.MountPoint {
	return []types.MountPoint{
		{Type: "volume", Name: volumeOfTheAgent, Destination: whereTheAgentsDataLies, RW: true},
		{Type: "bind", Source: hostsRunFolder, Destination: whereTheRunFolderLies + "/", RW: false},
		{Type: "bind", Source: folderInsideIt, Destination: whereTheInnerOneLies, RW: true},
		{Type: "bind", Source: socketOfTheDaemon, Destination: socketOfTheDaemon, RW: false},
	}
}

func destinationsOf(refs []VolumeRef) []string {
	destinations := make([]string, 0, len(refs))
	for _, ref := range refs {
		destinations = append(destinations, ref.Destination)
	}
	return destinations
}

func sourcesOfDumps(dumps []SQLiteRef) []string {
	sources := make([]string, 0, len(dumps))
	for _, dump := range dumps {
		sources = append(sources, dump.Source)
	}
	return sources
}

func TestARestoreLeavesOutWhatNoHelperIsGiven(t *testing.T) {
	man := aBackupThatHoldsTheRunFolder()
	left := leftOutOfRestore(man, mountsOfTheAgentNow())

	if len(left.leftOut) != 1 || left.leftOut[whereTheRunFolderLies] != hostsRunFolder {
		t.Fatalf("left out %v, want %s from %s and nothing else", left.leftOut, whereTheRunFolderLies, hostsRunFolder)
	}

	kept := left.manifestKept(man)
	if got, want := destinationsOf(kept.Volumes), []string{whereTheAgentsDataLies, whereTheInnerOneLies}; !slices.Equal(got, want) {
		t.Errorf("the restore reads the mounts %v, want %v", got, want)
	}
	if got, want := destinationsOf(kept.MountedBinds), []string{whereTheInnerOneLies}; !slices.Equal(got, want) {
		t.Errorf("the restore reads the binds %v, want %v", got, want)
	}
	// The folder inside is given to the helper, so it is restored. Its parent's
	// walk no longer stands for it.
	for _, ref := range slices.Concat(kept.Volumes, kept.MountedBinds) {
		if ref.NestedIn != "" {
			t.Errorf("%s is still read as lying in %s, which is left out", ref.Destination, ref.NestedIn)
		}
	}
	if got, want := sourcesOfDumps(kept.SQLiteDumps), []string{databaseOfTheAgent, databaseInTheInnerOne}; !slices.Equal(got, want) {
		t.Errorf("the restore lays back the databases %v, want %v", got, want)
	}
	// A restore ends with an error for a certificate it is told of and does not
	// find, so it is not told of one it did not write.
	if len(kept.Certificates) != 1 || kept.Certificates[0].Path != certificateOfTheAgent {
		t.Errorf("the restore reads back the certificates %+v, want %s alone", kept.Certificates, certificateOfTheAgent)
	}

	// The backup's own record is not rewritten.
	asItWas := len(man.Volumes) == 3 && len(man.MountedBinds) == 2 && len(man.SQLiteDumps) == 3 && len(man.Certificates) == 2
	if !asItWas || man.Volumes[2].NestedIn != whereTheRunFolderLies {
		t.Errorf("the manifest the restore was given was changed: %+v", man)
	}
}

// A restore of a chain reads one manifest for each generation. Each is read
// without what the restore leaves out, like the manifest of the backup chosen.
func TestEachGenerationOfAChainIsReadWithoutWhatIsLeftOut(t *testing.T) {
	recorded, err := json.Marshal(aBackupThatHoldsTheRunFolder())
	if err != nil {
		t.Fatal(err)
	}
	generation := &store.Backup{ID: backupOfTheAgent, ManifestJSON: string(recorded)}
	left := leftOutOfRestore(aBackupThatHoldsTheRunFolder(), mountsOfTheAgentNow())

	read := left.generationManifest(generation)
	if got, want := destinationsOf(read.Volumes), []string{whereTheAgentsDataLies, whereTheInnerOneLies}; !slices.Equal(got, want) {
		t.Errorf("the generation is read with the mounts %v, want %v", got, want)
	}
	if got, want := sourcesOfDumps(read.SQLiteDumps), []string{databaseOfTheAgent, databaseInTheInnerOne}; !slices.Equal(got, want) {
		t.Errorf("the generation lays back the databases %v, want %v", got, want)
	}

	whole := leftOutOfRestore(aBackupThatHoldsTheRunFolder(), nil).generationManifest(generation)
	if len(whole.Volumes) != 3 || len(whole.SQLiteDumps) != 3 {
		t.Errorf("a restore that leaves nothing out read the generation as %+v", whole)
	}
}

// A delta names the paths that were removed or replaced since its parent, and
// the restore has a helper remove them before it unpacks the delta. The ones
// that lie in a left-out mount are not among what that helper is asked for.
func TestWhatADeltaRemovedInALeftOutMountIsNotAskedOfAHelper(t *testing.T) {
	delta := aBackupThatHoldsTheRunFolder()
	delta.Deleted = []string{removedFromTheAgentsData, removedFromTheRunFolder, removedFromTheInnerOne, removedBesideTheRunFolder}
	delta.Replaced = []string{replacedInTheRunFolder, replacedInTheAgentsData}
	recorded, err := json.Marshal(delta)
	if err != nil {
		t.Fatal(err)
	}
	generation := &store.Backup{ID: backupOfTheAgent, ManifestJSON: string(recorded)}

	read := leftOutOfRestore(delta, mountsOfTheAgentNow()).generationManifest(generation)
	if want := []string{removedFromTheAgentsData, removedFromTheInnerOne, removedBesideTheRunFolder}; !slices.Equal(read.Deleted, want) {
		t.Errorf("the restore removes %v, want %v", read.Deleted, want)
	}
	if want := []string{replacedInTheAgentsData}; !slices.Equal(read.Replaced, want) {
		t.Errorf("the restore removes what was replaced at %v, want %v", read.Replaced, want)
	}

	whole := leftOutOfRestore(delta, nil).generationManifest(generation)
	if !slices.Equal(whole.Deleted, delta.Deleted) || !slices.Equal(whole.Replaced, delta.Replaced) {
		t.Errorf("a restore that leaves nothing out removes %v and %v, want every path the delta names", whole.Deleted, whole.Replaced)
	}
}

func TestTheFilesOfALeftOutMountAreNotLookedFor(t *testing.T) {
	left := leftOutOfRestore(aBackupThatHoldsTheRunFolder(), mountsOfTheAgentNow())
	index := VolIndex{Version: volIndexVersion, Entries: []FileEntry{
		{Path: "data/agent.db"},
		{Path: "host/run/docker.pid"},
		{Path: "host/run/lock/app.lock"},
		{Path: "host/run/agent/key"},
		{Path: "host/runner/file"},
	}}
	kept := left.indexKept(index)
	var paths []string
	for _, entry := range kept.Entries {
		paths = append(paths, entry.Path)
	}
	if want := []string{"data/agent.db", "host/run/agent/key", "host/runner/file"}; !slices.Equal(paths, want) {
		t.Errorf("the restore looks for %v, want %v", paths, want)
	}
	if kept.Version != index.Version || len(index.Entries) != 5 {
		t.Errorf("the index is not the same one without those files: %+v", kept)
	}
}

func TestARestoreLeavesNothingOutOfAnOrdinaryContainer(t *testing.T) {
	man := aBackupThatHoldsTheRunFolder()
	cases := map[string][]types.MountPoint{
		"the container mounts another folder there": {
			{Type: "bind", Source: "/srv/agent/run", Destination: whereTheRunFolderLies, RW: true},
		},
		"the socket lies where the backup recorded nothing": {
			{Type: "bind", Source: socketOfTheDaemon, Destination: socketOfTheDaemon},
			{Type: "bind", Source: "/", Destination: "/rootfs"},
		},
		"the container could not be described": nil,
	}
	for name, mounts := range cases {
		left := leftOutOfRestore(man, mounts)
		if len(left.leftOut) != 0 {
			t.Errorf("%s: left out %v", name, left.leftOut)
		}
		if left.manifestKept(man) != man {
			t.Errorf("%s: the restore reads a changed manifest", name)
		}
		index := VolIndex{Entries: []FileEntry{{Path: "host/run/docker.pid"}}}
		if kept := left.indexKept(index); len(kept.Entries) != 1 {
			t.Errorf("%s: the restore no longer looks for %v", name, index.Entries)
		}
	}
	if left := leftOutOfRestore(nil, mountsOfTheAgentNow()); len(left.leftOut) != 0 || left.manifestKept(nil) != nil {
		t.Errorf("a backup without a manifest left out %v", left.leftOut)
	}
}

// A volume the backup holds is left out as well where the container now
// mounts a folder that holds the socket: the helper has nothing there to
// write into.
func TestAVolumeIsLeftOutWhereTheContainerNowMountsTheHostsRoot(t *testing.T) {
	man := &Manifest{Volumes: []VolumeRef{{Type: "volume", Name: volumeOfTheAgent, Destination: whereTheAgentsDataLies}}}
	left := leftOutOfRestore(man, []types.MountPoint{{Type: "bind", Source: "/", Destination: whereTheAgentsDataLies}})
	if left.leftOut[whereTheAgentsDataLies] != "/" {
		t.Fatalf("left out %v", left.leftOut)
	}
	if kept := left.manifestKept(man); len(kept.Volumes) != 0 {
		t.Errorf("the restore still reads %+v", kept.Volumes)
	}
}

// A backup may record a mount of the container's own that lay inside the
// folder the socket lies in. Where the container no longer has that mount, its
// place is the folder's own, and its files would be written into the folder.
// It is left out with the folder, and named by itself.
func TestAMountTheContainerNoLongerHasIsLeftOutWithTheFolderItLayIn(t *testing.T) {
	man := aBackupThatHoldsTheRunFolder()
	withoutTheInnerOne := slices.DeleteFunc(mountsOfTheAgentNow(), func(point types.MountPoint) bool {
		return point.Destination == whereTheInnerOneLies
	})
	left := leftOutOfRestore(man, withoutTheInnerOne)

	want := map[string]string{whereTheRunFolderLies: hostsRunFolder, whereTheInnerOneLies: hostsRunFolder}
	if !maps.Equal(left.leftOut, want) {
		t.Fatalf("left out %v, want %v", left.leftOut, want)
	}
	kept := left.manifestKept(man)
	if got, want := destinationsOf(kept.Volumes), []string{whereTheAgentsDataLies}; !slices.Equal(got, want) {
		t.Errorf("the restore reads the mounts %v, want %v", got, want)
	}
	if got, want := sourcesOfDumps(kept.SQLiteDumps), []string{databaseOfTheAgent}; !slices.Equal(got, want) {
		t.Errorf("the restore lays back the databases %v, want %v", got, want)
	}
	if left.holds(databaseOfTheAgent) || !left.holds(databaseInTheInnerOne) {
		t.Errorf("the restore looks for %s, or no longer for %s", databaseInTheInnerOne, databaseOfTheAgent)
	}
}

func TestARestoreSaysWhatItLeavesOut(t *testing.T) {
	var said []string
	engine := &Engine{Log: func(_, level, message string) { said = append(said, level+" "+message) }}
	backup := &store.Backup{ID: backupOfTheAgent}

	engine.sayWhatIsLeftOut(backup, leftOutOfRestore(aBackupThatHoldsTheRunFolder(), mountsOfTheAgentNow()))
	if len(said) != 1 {
		t.Fatalf("the restore said %v, want one line for the one mount", said)
	}
	for _, part := range []string{"WARN", whereTheRunFolderLies, hostsRunFolder, "not restored"} {
		if !strings.Contains(said[0], part) {
			t.Errorf("the line does not say %q: %s", part, said[0])
		}
	}

	said = nil
	engine.sayWhatIsLeftOut(backup, leftOutOfRestore(aBackupThatHoldsTheRunFolder(), nil))
	if len(said) != 0 {
		t.Errorf("a restore that leaves nothing out said %v", said)
	}
}

// What a restore works out at its start is all three: what it leaves out, the
// line that says so, and the manifest it reads from there on.
func TestARestoreStartsByLeavingOutSayingSoAndReadingWhatIsKept(t *testing.T) {
	var said []string
	engine := &Engine{Log: func(_, level, message string) { said = append(said, level+" "+message) }}
	man := aBackupThatHoldsTheRunFolder()

	left, read := engine.leavingOut(&store.Backup{ID: backupOfTheAgent}, man, mountsOfTheAgentNow())
	if !left.holds(databaseInTheRunFolder) || left.holds(databaseOfTheAgent) {
		t.Errorf("the restore leaves out %v", left.leftOut)
	}
	if len(said) != 1 || !strings.Contains(said[0], whereTheRunFolderLies) {
		t.Errorf("the restore said %v, want one line about %s", said, whereTheRunFolderLies)
	}
	if got, want := destinationsOf(read.Volumes), []string{whereTheAgentsDataLies, whereTheInnerOneLies}; !slices.Equal(got, want) {
		t.Errorf("the restore reads the mounts %v, want %v", got, want)
	}

	said = nil
	if _, whole := engine.leavingOut(&store.Backup{ID: backupOfTheAgent}, man, nil); whole != man || len(said) != 0 {
		t.Errorf("a restore into an ordinary container reads a changed manifest, or said %v", said)
	}
}

// A selection saved before this named the host's /var/run like any other bind.
// The backup made from it now holds the container's own mounts, and says which
// one it no longer holds.
func TestABackupSaysWhatItsSelectionNamesAndItNoLongerHolds(t *testing.T) {
	var said []string
	engine := &Engine{Store: testStoreT(t), Log: func(_, level, message string) { said = append(said, level+" "+message) }}
	agent := types.ContainerJSON{
		ContainerJSONBase: &types.ContainerJSONBase{Name: "/" + nameOfTheAgent},
		Mounts:            mountsOfTheAgentNow(),
	}
	everyMount := []string{whereTheAgentsDataLies, whereTheRunFolderLies, whereTheInnerOneLies}
	engine.saveMountSelection(nodeOfTheAgent, nameOfTheAgent, everyMount, everyMount)

	saved := Options{NodeID: nodeOfTheAgent}
	asked := Options{NodeID: nodeOfTheAgent, IncludeMounts: everyMount, SelectionEphemeral: true}
	for name, opts := range map[string]Options{"the saved selection": saved, "a selection the backup was asked for": asked} {
		said = nil
		destinations, _, _ := engine.selectMounts(context.Background(), nil, agent, opts, backupOfTheAgent, dumpedData{})
		if want := []string{whereTheAgentsDataLies, whereTheInnerOneLies}; !slices.Equal(destinations, want) {
			t.Errorf("%s: the backup holds %v, want %v", name, destinations, want)
		}
		about := slices.DeleteFunc(slices.Clone(said), func(line string) bool { return !strings.Contains(line, "not part of this backup") })
		if len(about) != 1 || !strings.Contains(about[0], whereTheRunFolderLies) || !strings.Contains(about[0], hostsRunFolder) {
			t.Errorf("%s: the backup said %v, want one line about %s from %s", name, said, whereTheRunFolderLies, hostsRunFolder)
		}
	}

	said = nil
	engine.sayWhatTheSelectionNoLongerHolds(backupOfTheAgent, Options{NodeID: nodeOfTheAgent, IncludeMounts: []string{whereTheAgentsDataLies}}, nameOfTheAgent, agent.Mounts)
	if len(said) != 0 {
		t.Errorf("a selection that names no such mount was told %v", said)
	}
}

func TestAPathIsWithheldByTheInnermostMountThatHoldsIt(t *testing.T) {
	heldBy := map[string]string{
		"/host/run/app.pid":   hostsRunFolder,
		whereTheRunFolderLies: hostsRunFolder,
		socketOfTheDaemon:     socketOfTheDaemon,
	}
	notHeld := []string{
		"/host/run/agent/key", // in a mount of the agent's own, inside the run folder
		databaseOfTheAgent,
		"/host/runner/file", // only starts like the run folder
		"/etc/hosts",        // in no mount at all
	}
	for containerPath, want := range heldBy {
		if source, withheld := withheldMountHolding(mountsOfTheAgentNow(), containerPath); !withheld || source != want {
			t.Errorf("%s: withheld=%v from %q, want it withheld from %s", containerPath, withheld, source, want)
		}
	}
	for _, containerPath := range notHeld {
		if source, withheld := withheldMountHolding(mountsOfTheAgentNow(), containerPath); withheld {
			t.Errorf("%s is withheld, from %s", containerPath, source)
		}
	}
}

// anEngineWhoseDaemon returns an engine, and a backup of the agent on a node
// whose daemon is a stand-in. The stand-in answers the ping, says what the
// agent mounts when it is one that does, and refuses everything else. The
// function returned lists what it refused.
func anEngineWhoseDaemon(t *testing.T, saysWhatTheAgentMounts bool) (*Engine, *store.Backup, func() []string) {
	t.Helper()
	var mutex sync.Mutex
	var refused []string
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		asksWhatTheAgentMounts := strings.HasSuffix(r.URL.Path, questionAboutTheAgent)
		switch {
		case strings.HasSuffix(r.URL.Path, pingOfTheDaemon):
		case asksWhatTheAgentMounts && saysWhatTheAgentMounts:
			_ = json.NewEncoder(w).Encode(types.ContainerJSON{
				ContainerJSONBase: &types.ContainerJSONBase{ID: nameOfTheAgent, Name: "/" + nameOfTheAgent},
				Mounts:            mountsOfTheAgentNow(),
			})
		default:
			mutex.Lock()
			refused = append(refused, r.Method+" "+r.URL.Path)
			mutex.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(refusalOfAnythingElse))
		}
	}))
	t.Cleanup(daemon.Close)
	registry := dockercli.NewRegistry()
	engine, backup := cloneEngine(t, registry)
	registry.Set(dockercli.NodeConn{ID: backup.NodeID, Transport: dockercli.TransportTCPProxy, Address: "tcp://" + daemon.Listener.Addr().String()})
	return engine, backup, func() []string {
		mutex.Lock()
		defer mutex.Unlock()
		return slices.Clone(refused)
	}
}

// One file of a backup is put back by the daemon's own copy into the
// container, through the container's mounts, after a helper has set the file
// that is there aside. Where the container mounts a folder the Docker socket
// lies in, the file is not put back, and the daemon is asked for nothing but
// what the container mounts.
func TestOneFileIsNotPutBackWhereTheContainerMountsTheSocketsFolder(t *testing.T) {
	engine, backup, refused := anEngineWhoseDaemon(t, describesTheAgent)

	err := engine.RestoreOneFile(context.Background(), backup, "", fileInTheRunFolder, backup.NodeID, nameOfTheAgent, keepWhatIsThere)
	if !errors.Is(err, ErrWithheldMount) {
		t.Fatalf("the restore of %s gave %v, want it refused for where the file lies", fileInTheRunFolder, err)
	}
	if !strings.Contains(err.Error(), hostsRunFolder) {
		t.Errorf("the refusal does not name %s: %v", hostsRunFolder, err)
	}
	if asked := refused(); len(asked) != 0 {
		t.Errorf("the daemon was asked for more than what the container mounts: %v", asked)
	}
}

// Whether a file lies in such a mount is read from the daemon. A daemon that
// does not say what the container mounts gets no file put back: the restore
// ends there, with that failure, and asks the daemon for nothing more.
func TestOneFileIsNotPutBackWhenTheDaemonDoesNotSayWhatTheContainerMounts(t *testing.T) {
	engine, backup, refused := anEngineWhoseDaemon(t, describesNothing)

	err := engine.RestoreOneFile(context.Background(), backup, "", fileInTheRunFolder, backup.NodeID, nameOfTheAgent, keepWhatIsThere)
	endedAtTheQuestion := err != nil && !errors.Is(err, ErrWithheldMount) && strings.Contains(err.Error(), failureOfTheQuestion)
	if !endedAtTheQuestion {
		t.Fatalf("the restore of %s gave %v, want it to end where the container's mounts could not be read", fileInTheRunFolder, err)
	}
	asked := refused()
	askedTheOneQuestion := len(asked) == 1 && strings.HasSuffix(asked[0], questionAboutTheAgent)
	if !askedTheOneQuestion {
		t.Errorf("the daemon was asked %v, want the one question about what the container mounts", asked)
	}
}

func TestAFolderThatHoldsTheSocketIsNoBackupCandidate(t *testing.T) {
	candidates := candidateMounts(mountsOfTheAgentNow())
	var destinations []string
	for _, candidate := range candidates {
		destinations = append(destinations, candidate.Destination)
	}
	if want := []string{whereTheAgentsDataLies, whereTheInnerOneLies}; !slices.Equal(destinations, want) {
		t.Errorf("a backup is offered %v, want %v", destinations, want)
	}
}
