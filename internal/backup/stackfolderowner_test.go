package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/klauspost/compress/zstd"

	"dockback/internal/dockercli"
	"dockback/internal/store"
)

// Whose a stack's rebuilt folder is when the stack is restored as a whole. A
// restore of one container read the ids the container declares. A restore of a
// whole stack was handed the names of each service's variables without their
// values, so the ids a service declares never counted there.

const (
	nodeOfTheShop             = "node-of-the-shop"
	projectOfTheShop          = "shop"
	logOfTheShopsRestore      = "stack:shop"
	folderOfTheShop           = "/srv/stacks/shop"
	composeFileOfTheShop      = "docker-compose.yml"
	databaseOfTheShop         = "database"
	applicationOfTheShop      = "application"
	containerOfItsDatabase    = "shop-database-1"
	containerOfItsApplication = "shop-application-1"

	pinnedForTheApplication  = "1500:1600"
	recordedForTheFolder     = "1200:1300"
	declaredByTheApplication = "1357:2468"
	declaredByTheDatabase    = "1100:1150"
	declaredInTheBackup      = "1700:1750"
	noOwnerIsKnown           = ""
	betweenTheIdsOfAnOwner   = ":"

	userIDVariable       = "PUID"
	groupIDVariable      = "PGID"
	variableWithItsValue = "%s=%s"
	variableBesideTheIds = "TZ=UTC"

	recordOfAContainerInTheWorkFolder = "inspect.json"
	reconstructionInTheWorkFolder     = "docker-compose.yml"
	reconstructionOfAService          = "services:\n  %s:\n    image: scratch\n"
	modeOfAFileInTheWorkFolder        = 0o600
	algorithmOfTheShopsArchives       = "zstd"
	formatOfTheShopsArchives          = "tar"
	whereTheShopsBackupsLie           = "local"
	copyTheShopWasNeverSentTo         = "a-destination-the-shop-was-never-sent-to"
	saidOfAChosenCopyThatIsNotThere   = "no readable copy on the chosen source"
	statusOfAFinishedBackup           = "success"
	idOfTheBackupOfAService           = "backup-of-%s"
	keyOfTheArchiveOfAService         = nodeOfTheShop + "/%s/%s.dback"
	whenTheShopWasBackedUp            = 1_000_000

	versionOfTheDaemonsAPI     = "1.44"
	headerOfTheDaemonsVersion  = "API-Version"
	headerOfAnAnswersType      = "Content-Type"
	typeOfTheDaemonsAnswers    = "application/json"
	addressOfTheDaemon         = "tcp://%s"
	listOfTheDaemonsContainers = "/containers/json"
	questionAboutAContainer    = "/containers/%s/json"
	idOfAContainer             = "id-of-%s"
	startOfAContainersName     = "/"
	noSuchContainer            = `{"message":"no such container"}`
	levelOfAWarning            = "WARN"
	// In quotes, which the name of the service's container does not come in.
	serviceAsTheLogNamesIt = "%q"

	saidOfAServiceThatCannotBeRead = "do not count for whose the stack folder is"
	saidOfAFolderThatIsNotWritten  = "Not writing"
)

// declaring is an environment whose PUID and PGID say owner, beside a variable
// that says nothing about who runs the application.
func declaring(t *testing.T, owner string) []string {
	t.Helper()
	userID, groupID, found := strings.Cut(owner, betweenTheIdsOfAnOwner)
	if !found {
		t.Fatalf("%q is not an owner written as uid:gid", owner)
	}
	return []string{
		variableBesideTheIds,
		fmt.Sprintf(variableWithItsValue, userIDVariable, userID),
		fmt.Sprintf(variableWithItsValue, groupIDVariable, groupID),
	}
}

// recordOf is what a daemon says of a container, and what a backup keeps of it.
func recordOf(name string, environment []string) types.ContainerJSON {
	return types.ContainerJSON{
		ContainerJSONBase: &types.ContainerJSONBase{ID: fmt.Sprintf(idOfAContainer, name), Name: startOfAContainersName + name},
		Config:            &container.Config{Env: environment},
	}
}

// daemonOfTheShop stands in for the daemon of the node the stack is restored
// onto. It lists the containers it has, says the environment of each, and
// keeps what it was asked.
type daemonOfTheShop struct {
	mutex        sync.Mutex
	environments map[string][]string
	asked        []string
}

func (daemon *daemonOfTheShop) names() []string {
	return slices.Sorted(maps.Keys(daemon.environments))
}

func (daemon *daemonOfTheShop) listed() []types.Container {
	list := []types.Container{}
	for _, name := range daemon.names() {
		list = append(list, types.Container{ID: fmt.Sprintf(idOfAContainer, name), Names: []string{startOfAContainersName + name}})
	}
	return list
}

func (daemon *daemonOfTheShop) described(path string) (types.ContainerJSON, bool) {
	for _, name := range daemon.names() {
		if strings.HasSuffix(path, fmt.Sprintf(questionAboutAContainer, fmt.Sprintf(idOfAContainer, name))) {
			return recordOf(name, daemon.environments[name]), true
		}
	}
	return types.ContainerJSON{}, false
}

func (daemon *daemonOfTheShop) answer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(headerOfTheDaemonsVersion, versionOfTheDaemonsAPI)
	w.Header().Set(headerOfAnAnswersType, typeOfTheDaemonsAnswers)
	if strings.HasSuffix(r.URL.Path, pingOfTheDaemon) {
		return
	}
	daemon.mutex.Lock()
	daemon.asked = append(daemon.asked, r.URL.Path)
	daemon.mutex.Unlock()
	if strings.HasSuffix(r.URL.Path, listOfTheDaemonsContainers) {
		_ = json.NewEncoder(w).Encode(daemon.listed())
		return
	}
	record, found := daemon.described(r.URL.Path)
	if !found {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(noSuchContainer))
		return
	}
	_ = json.NewEncoder(w).Encode(record)
}

func (daemon *daemonOfTheShop) address(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(daemon.answer))
	t.Cleanup(server.Close)
	return fmt.Sprintf(addressOfTheDaemon, server.Listener.Addr())
}

func (daemon *daemonOfTheShop) client(t *testing.T) *client.Client {
	t.Helper()
	connection, err := client.NewClientWithOpts(client.WithHost(daemon.address(t)), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	return connection
}

// registry knows the shop's node, with this stand-in as its daemon.
func (daemon *daemonOfTheShop) registry(t *testing.T) *dockercli.Registry {
	t.Helper()
	registry := dockercli.NewRegistry()
	registry.Set(dockercli.NodeConn{ID: nodeOfTheShop, Transport: dockercli.TransportTCPProxy, Address: daemon.address(t)})
	return registry
}

func (daemon *daemonOfTheShop) wasAsked() []string {
	daemon.mutex.Lock()
	defer daemon.mutex.Unlock()
	return slices.Clone(daemon.asked)
}

// shopService describes one service of the stack and the backup it is restored
// from: the environment the backup's record of the container holds, and the
// owner the backup recorded for the stack's folder.
type shopService struct {
	service        string
	container      string
	recorded       []string
	withoutARecord bool
	folderOwner    string
}

// inTheWorkFolder writes one file of a backup that is about to be packed.
func inTheWorkFolder(t *testing.T, work, name string, content []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(work, name), content, modeOfAFileInTheWorkFolder); err != nil {
		t.Fatal(err)
	}
}

// backedUp stores a backup of the service whose archive can be read back, and
// returns the service as a restore of the stack holds it. The archive holds a
// compose file rebuilt for the service, and no compose file of the operator's.
func (service shopService) backedUp(t *testing.T, engine *Engine) *stackService {
	t.Helper()
	work := t.TempDir()
	inTheWorkFolder(t, work, reconstructionInTheWorkFolder, []byte(fmt.Sprintf(reconstructionOfAService, service.service)))
	if !service.withoutARecord {
		record, err := json.Marshal(recordOf(service.container, service.recorded))
		if err != nil {
			t.Fatal(err)
		}
		inTheWorkFolder(t, work, recordOfAContainerInTheWorkFolder, record)
	}
	id := fmt.Sprintf(idOfTheBackupOfAService, service.service)
	manifest := &Manifest{
		Version: ManifestVersion, BackupID: id, TargetName: service.container, KeyFingerprint: engine.KeyFP,
		Format:          Format{Algorithm: algorithmOfTheShopsArchives, Archive: formatOfTheShopsArchives},
		StackWorkingDir: folderOfTheShop, ComposeFile: composeFileOfTheShop,
		ProjectFolder: &ProjectFolderRef{Dir: folderOfTheShop, Owner: service.folderOwner},
	}
	storageKey := fmt.Sprintf(keyOfTheArchiveOfAService, service.container, id)
	cipherSHA, _, err := engine.packEncryptStore(context.Background(), work, manifest, storageKey, algorithmOfTheShopsArchives, zstd.SpeedDefault, 0)
	if err != nil {
		t.Fatal(err)
	}
	backup := &store.Backup{ID: id, NodeID: nodeOfTheShop, Status: statusOfAFinishedBackup, TargetName: service.container, CreatedAt: whenTheShopWasBackedUp}
	if err := engine.Store.CreateBackup(backup); err != nil {
		t.Fatal(err)
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	backup.CipherSHA256, backup.StorageKey, backup.ManifestJSON = cipherSHA, storageKey, string(manifestJSON)
	backup.LocationsJSON = mustJSON([]Location{{Kind: whereTheShopsBackupsLie, Name: whereTheShopsBackupsLie, Type: whereTheShopsBackupsLie}})
	if err := engine.Store.UpdateBackup(backup); err != nil {
		t.Fatal(err)
	}
	return &stackService{service: service.service, backup: backup, man: manifest}
}

// ownerOfTheShopsFolder asks whose the folder of the stack is, as a restore of
// the whole stack does once its services are in place.
func ownerOfTheShopsFolder(t *testing.T, engine *Engine, daemon *daemonOfTheShop, order ...*stackService) string {
	t.Helper()
	return engine.stackFolderOwner(context.Background(), daemon.client(t), nodeOfTheShop, order, StackRestoreOptions{}, logOfTheShopsRestore)
}

// The gap this closes. The database comes first in the order and declares
// nothing, so the application's ids are the stack's answer.
func TestAStackFolderGoesToTheIdsAServiceDeclares(t *testing.T) {
	engine := synthEngine(t)
	daemon := &daemonOfTheShop{environments: map[string][]string{
		containerOfItsDatabase:    {variableBesideTheIds},
		containerOfItsApplication: declaring(t, declaredByTheApplication),
	}}
	database := shopService{service: databaseOfTheShop, container: containerOfItsDatabase}.backedUp(t, engine)
	application := shopService{service: applicationOfTheShop, container: containerOfItsApplication}.backedUp(t, engine)

	owner := ownerOfTheShopsFolder(t, engine, daemon, database, application)

	if owner != declaredByTheApplication {
		t.Errorf("the folder goes to %q, want the ids the application declares, %s", owner, declaredByTheApplication)
	}
}

// One folder, one answer. What a restore knows without reading a container
// comes first for every service, so the ids an earlier service declares do not
// outrank a later service's pin, or the owner its backup recorded for the
// folder. No container is read for an answer that is already there.
func TestAPinOrARecordedOwnerOfAnyServiceComesBeforeTheIdsAnyDeclares(t *testing.T) {
	scenarios := []struct {
		what           string
		pinned         string
		recorded       string
		wantTheOwnerOf string
	}{
		{what: "a later service is pinned", pinned: pinnedForTheApplication, wantTheOwnerOf: pinnedForTheApplication},
		{what: "a later service's backup recorded the folder's owner", recorded: recordedForTheFolder, wantTheOwnerOf: recordedForTheFolder},
	}
	for _, scenario := range scenarios {
		engine := synthEngine(t)
		daemon := &daemonOfTheShop{environments: map[string][]string{
			containerOfItsDatabase:    declaring(t, declaredByTheDatabase),
			containerOfItsApplication: declaring(t, declaredByTheApplication),
		}}
		database := shopService{service: databaseOfTheShop, container: containerOfItsDatabase}.backedUp(t, engine)
		application := shopService{service: applicationOfTheShop, container: containerOfItsApplication, folderOwner: scenario.recorded}.backedUp(t, engine)
		if err := engine.SetRestoreOwnership(nodeOfTheShop, containerOfItsApplication, scenario.pinned); err != nil {
			t.Fatal(err)
		}

		owner := ownerOfTheShopsFolder(t, engine, daemon, database, application)

		if owner != scenario.wantTheOwnerOf {
			t.Errorf("%s: the folder goes to %q, want %s", scenario.what, owner, scenario.wantTheOwnerOf)
		}
		if asked := daemon.wasAsked(); len(asked) != 0 {
			t.Errorf("%s: a container was read although the answer was there: %v", scenario.what, asked)
		}
	}
}

// Between a pin and a recorded owner the first service in the order that has
// either one answers, as it did before the declared ids counted.
func TestTheFirstServiceWithAPinOrARecordedOwnerStillAnswers(t *testing.T) {
	engine := synthEngine(t)
	daemon := &daemonOfTheShop{}
	database := shopService{service: databaseOfTheShop, container: containerOfItsDatabase, folderOwner: recordedForTheFolder}.backedUp(t, engine)
	application := shopService{service: applicationOfTheShop, container: containerOfItsApplication}.backedUp(t, engine)
	if err := engine.SetRestoreOwnership(nodeOfTheShop, containerOfItsApplication, pinnedForTheApplication); err != nil {
		t.Fatal(err)
	}

	owner := ownerOfTheShopsFolder(t, engine, daemon, database, application)

	if owner != recordedForTheFolder {
		t.Errorf("the folder goes to %q, want what the first service knows, %s", owner, recordedForTheFolder)
	}
}

// Among the services that declare ids, the first in the order answers.
func TestTheFirstServiceThatDeclaresIdsAnswers(t *testing.T) {
	engine := synthEngine(t)
	daemon := &daemonOfTheShop{environments: map[string][]string{
		containerOfItsDatabase:    declaring(t, declaredByTheDatabase),
		containerOfItsApplication: declaring(t, declaredByTheApplication),
	}}
	database := shopService{service: databaseOfTheShop, container: containerOfItsDatabase}.backedUp(t, engine)
	application := shopService{service: applicationOfTheShop, container: containerOfItsApplication}.backedUp(t, engine)

	owner := ownerOfTheShopsFolder(t, engine, daemon, database, application)

	if owner != declaredByTheDatabase {
		t.Errorf("the folder goes to %q, want the ids of the first service that declares any, %s", owner, declaredByTheDatabase)
	}
}

// A files-only restore can find the node without the stack's containers. A
// service with no container is read from the backup's record of it.
func TestAServiceWithNoContainerIsReadFromItsBackup(t *testing.T) {
	engine := synthEngine(t)
	daemon := &daemonOfTheShop{}
	application := shopService{service: applicationOfTheShop, container: containerOfItsApplication, recorded: declaring(t, declaredInTheBackup)}.backedUp(t, engine)

	owner := ownerOfTheShopsFolder(t, engine, daemon, application)

	if owner != declaredInTheBackup {
		t.Errorf("the folder goes to %q, want the ids the backup's record declares, %s", owner, declaredInTheBackup)
	}
	if asked := daemon.wasAsked(); len(asked) != 1 || !strings.HasSuffix(asked[0], listOfTheDaemonsContainers) {
		t.Errorf("the daemon was asked %v, want its list of containers and nothing more", asked)
	}
}

// The container as the restore leaves it says what runs now. An operator who
// changed the ids since the backup gets the folder under the new ones.
func TestAServicesContainerIsReadBeforeItsBackup(t *testing.T) {
	engine := synthEngine(t)
	daemon := &daemonOfTheShop{environments: map[string][]string{containerOfItsApplication: declaring(t, declaredByTheApplication)}}
	application := shopService{service: applicationOfTheShop, container: containerOfItsApplication, recorded: declaring(t, declaredInTheBackup)}.backedUp(t, engine)

	owner := ownerOfTheShopsFolder(t, engine, daemon, application)

	if owner != declaredByTheApplication {
		t.Errorf("the folder goes to %q, want the ids the container declares now, %s", owner, declaredByTheApplication)
	}
}

// Every service of a stack is restored from the copy the operator chose, and a
// backup's record of its container is asked of that copy too. The copy chosen
// here is one the backup was never sent to, which the log says of the read.
func TestABackupsRecordIsAskedOfTheCopyTheOperatorChose(t *testing.T) {
	var lines []string
	engine := synthEngine(t)
	engine.Log = captureLog(&lines)
	daemon := &daemonOfTheShop{}
	application := shopService{service: applicationOfTheShop, container: containerOfItsApplication, recorded: declaring(t, declaredInTheBackup)}.backedUp(t, engine)
	fromTheChosenCopy := StackRestoreOptions{Source: copyTheShopWasNeverSentTo}

	owner := engine.stackFolderOwner(context.Background(), daemon.client(t), nodeOfTheShop, []*stackService{application}, fromTheChosenCopy, logOfTheShopsRestore)

	if owner != declaredInTheBackup {
		t.Errorf("the folder goes to %q, want the ids the backup's record declares, %s", owner, declaredInTheBackup)
	}
	saysTheChosenCopyWasAsked := slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, saidOfAChosenCopyThatIsNotThere) })
	if !saysTheChosenCopyWasAsked {
		t.Errorf("the log holds %q, want it to say that the chosen copy could not be read", lines)
	}
}

// Root is no better answer than what Docker made, whoever says it, and a
// service that declares nothing says nothing. The folder then stays root's.
func TestAStackFolderStaysRootsWhenNoServiceKnowsAnOwner(t *testing.T) {
	engine := synthEngine(t)
	daemon := &daemonOfTheShop{environments: map[string][]string{
		containerOfItsDatabase:    {variableBesideTheIds},
		containerOfItsApplication: declaring(t, rootOwner),
	}}
	database := shopService{service: databaseOfTheShop, container: containerOfItsDatabase, folderOwner: rootOwner}.backedUp(t, engine)
	application := shopService{service: applicationOfTheShop, container: containerOfItsApplication}.backedUp(t, engine)

	owner := ownerOfTheShopsFolder(t, engine, daemon, database, application)

	if owner != noOwnerIsKnown {
		t.Errorf("the folder goes to %q, want no owner, so that it stays as Docker made it", owner)
	}
}

// A service that has neither a container nor a record in its backup cannot be
// read. The log names it, and the next service is asked.
func TestAServiceThatCannotBeReadIsNamedAndTheNextOneIsAsked(t *testing.T) {
	var lines []string
	engine := synthEngine(t)
	engine.Log = captureLog(&lines)
	daemon := &daemonOfTheShop{environments: map[string][]string{containerOfItsApplication: declaring(t, declaredByTheApplication)}}
	database := shopService{service: databaseOfTheShop, container: containerOfItsDatabase, withoutARecord: true}.backedUp(t, engine)
	application := shopService{service: applicationOfTheShop, container: containerOfItsApplication}.backedUp(t, engine)

	owner := ownerOfTheShopsFolder(t, engine, daemon, database, application)

	if owner != declaredByTheApplication {
		t.Errorf("the folder goes to %q, want the ids of the service that could be read, %s", owner, declaredByTheApplication)
	}
	warnings := slices.DeleteFunc(slices.Clone(lines), func(line string) bool { return !strings.HasPrefix(line, levelOfAWarning) })
	namedAsAService := fmt.Sprintf(serviceAsTheLogNamesIt, databaseOfTheShop)
	saysWhichServiceWasNotRead := len(warnings) == 1 && strings.Contains(warnings[0], namedAsAService)
	if !saysWhichServiceWasNotRead {
		t.Errorf("the log holds the warnings %q, want one that names the service %s", warnings, namedAsAService)
	}
}

// A service with no backup in this restore has nothing to say, and is passed
// over for both kinds of answer.
func TestAServiceWithoutItsBackupIsPassedOver(t *testing.T) {
	engine := synthEngine(t)
	daemon := &daemonOfTheShop{environments: map[string][]string{containerOfItsApplication: declaring(t, declaredByTheApplication)}}
	withoutItsBackup := &stackService{service: databaseOfTheShop}
	application := shopService{service: applicationOfTheShop, container: containerOfItsApplication}.backedUp(t, engine)

	owner := ownerOfTheShopsFolder(t, engine, daemon, nil, withoutItsBackup, application)

	if owner != declaredByTheApplication {
		t.Errorf("the folder goes to %q, want the ids of the service that has its backup, %s", owner, declaredByTheApplication)
	}
}

// saysSomewhere reports whether a line of the log holds what.
func saysSomewhere(lines []string, what string) bool {
	return slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, what) })
}

// aRestoreOfTheShopsFolder rebuilds the folder of a stack whose one service has
// no container on the node and no record of one in its backup, so that asking
// whose the folder is leaves a line in the log. It returns that log and how
// the rebuild ended.
func aRestoreOfTheShopsFolder(t *testing.T, options StackRestoreOptions) ([]string, error) {
	t.Helper()
	var lines []string
	engine := synthEngine(t)
	engine.Log = captureLog(&lines)
	daemon := &daemonOfTheShop{}
	engine.Reg = daemon.registry(t)
	application := shopService{service: applicationOfTheShop, container: containerOfItsApplication, withoutARecord: true}.backedUp(t, engine)
	err := engine.reconstructStackCompose(context.Background(), nodeOfTheShop, projectOfTheShop, []*stackService{application}, options, logOfTheShopsRestore)
	return lines, err
}

// The answer can cost a read of each service's container or archive, and a
// line in the log about a service that could not be read. A restore of some of
// a stack's services, whose backups hold no compose file of the operator's
// own, writes no folder, and so does not ask whose the folder would be.
func TestARestoreThatWritesNoFolderDoesNotAskWhoseItWouldBe(t *testing.T) {
	lines, err := aRestoreOfTheShopsFolder(t, StackRestoreOptions{ReconstructHost: true, Services: []string{applicationOfTheShop}})

	if err != nil {
		t.Fatalf("the restore ended with %v, want it to end well without a folder", err)
	}
	if !saysSomewhere(lines, saidOfAFolderThatIsNotWritten) {
		t.Fatalf("the test is void: the log does not say that no folder is written: %q", lines)
	}
	if saysSomewhere(lines, saidOfAServiceThatCannotBeRead) {
		t.Errorf("the restore asked whose a folder is that it does not write: %q", lines)
	}
}

// A restore of the whole stack writes the folder, and asks whose it is on the
// way there. The stand-in daemon makes no helper, so the write itself fails.
func TestARestoreThatWritesTheFolderAsksWhoseItIs(t *testing.T) {
	lines, err := aRestoreOfTheShopsFolder(t, StackRestoreOptions{ReconstructHost: true})

	if err == nil {
		t.Fatalf("the test is void: the folder was written by a daemon that makes no helper: %q", lines)
	}
	if !saysSomewhere(lines, saidOfAServiceThatCannotBeRead) {
		t.Errorf("the restore went to write the folder without asking whose it is: %q", lines)
	}
}

// What went wrong before: the names of a container's variables, which is what
// a manifest keeps of them, declare no ids. Their values do.
func TestTheNamesOfAContainersVariablesDeclareNoOwner(t *testing.T) {
	if owner := declaredOwner([]string{userIDVariable, groupIDVariable}); owner != noOwnerIsKnown {
		t.Errorf("the names alone gave the owner %q", owner)
	}
	if owner := declaredOwner(declaring(t, declaredByTheApplication)); owner != declaredByTheApplication {
		t.Errorf("the values gave the owner %q, want %s", owner, declaredByTheApplication)
	}
}
