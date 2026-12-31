package backup

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dockback/internal/dockercli"
)

const (
	partialNode          = "this-machine"
	partialProject       = "shop"
	composeInTheFolder   = "compose.yml"
	backupsCompose       = "services:\n  catalog:\n    image: example-app:1\n  search:\n    image: example-app:1\n"
	editedSince          = "services:\n  catalog:\n    image: example-app:2\n  search:\n    image: example-app:2\n  added-since:\n    image: example-app:2\n"
	backupsEnv           = "APP_MODE=production\n"
	editedEnvSince       = "APP_MODE=staging\n"
	envInTheFolder       = ".env"
	operatorsFileMode    = 0o640
	partialFolderTimeout = 5 * time.Minute
	unixScheme           = "unix://"
)

// stackFolderOnThisMachine is one member of a project whose backup holds the
// operator's own compose file and .env, on an engine whose node is the local
// Docker daemon, and the project folder the restore writes to.
func stackFolderOnThisMachine(t *testing.T) (*Engine, []*stackService, string) {
	t.Helper()
	cli := redactionClient(t)
	e := synthEngine(t)
	e.Reg = dockercli.NewRegistry()
	e.Reg.Set(dockercli.NodeConn{ID: partialNode, Transport: dockercli.TransportLocalProxy, Address: overTCP(t, cli.DaemonHost())})
	t.Cleanup(func() { e.Reg.Remove(partialNode) })
	folder := filepath.Join(t.TempDir(), partialProject)
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	man := &Manifest{
		BackupID: "catalog-backup", NodeID: partialNode, TargetName: "catalog", Stack: partialProject, Service: "catalog",
		Image: "example-app:1", StackWorkingDir: folder, ComposeFile: composeInTheFolder,
	}
	packed, err := TestOnlyPackedBackup(e, man, map[string][]byte{
		"docker-compose.yml": []byte("services:\n  catalog:\n    image: example-app:1\n"),
		filepath.Join("original-compose", composeInTheFolder):  []byte(backupsCompose),
		filepath.Join("original-compose", stackEnvArchiveName): []byte(backupsEnv),
	})
	if err != nil {
		t.Fatal(err)
	}
	recorded := &Manifest{}
	if err := unmarshal(packed.ManifestJSON, recorded); err != nil {
		t.Fatal(err)
	}
	return e, []*stackService{{service: "catalog", backup: packed, man: recorded}}, folder
}

// overTCP gives the local daemon's Unix socket a loopback TCP address for the
// length of the test: a node of the registry is reached over TCP, as through a
// socket proxy, and this stands where that proxy does. A daemon that is on TCP
// already is used as it is.
func overTCP(t *testing.T, daemonHost string) string {
	t.Helper()
	socket, isSocket := strings.CutPrefix(daemonHost, unixScheme)
	if !isSocket {
		return daemonHost
	}
	door, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { door.Close() })
	go func() {
		for {
			inbound, acceptErr := door.Accept()
			if acceptErr != nil {
				return
			}
			go passThrough(inbound, socket)
		}
	}()
	return "tcp://" + door.Addr().String()
}

func passThrough(inbound net.Conn, socket string) {
	defer inbound.Close()
	daemon, err := net.Dial("unix", socket)
	if err != nil {
		return
	}
	defer daemon.Close()
	// Each direction ends by closing only its own writing side: a helper that
	// is sent a file on its input waits for exactly that to know the file ended.
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		_, _ = io.Copy(daemon, inbound)
		_ = daemon.(*net.UnixConn).CloseWrite()
	}()
	_, _ = io.Copy(inbound, daemon)
	_ = inbound.(*net.TCPConn).CloseWrite()
	<-sent
}

func putInFolder(t *testing.T, folder, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(folder, name), []byte(body), operatorsFileMode); err != nil {
		t.Fatal(err)
	}
}

func folderFile(t *testing.T, folder, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(folder, name))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return string(body)
}

func folderListing(t *testing.T, folder string) string {
	t.Helper()
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return strings.Join(names, " ")
}

func writeTheFolder(t *testing.T, e *Engine, order []*stackService, selection []string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), partialFolderTimeout)
	defer cancel()
	return e.reconstructStackCompose(ctx, partialNode, partialProject, order, StackRestoreOptions{ReconstructHost: true, Services: selection}, "")
}

// WEB-10: a restore of some of a project's services wrote the backup's compose
// file and .env over the ones in the folder, renaming those aside, while the
// page says a partial restore does not rewrite the compose file. The folder's
// files also describe the services the restore leaves alone.
func TestARestoreOfPartOfAProjectLeavesTheFilesInItsFolderAlone(t *testing.T) {
	e, order, folder := stackFolderOnThisMachine(t)
	putInFolder(t, folder, composeInTheFolder, editedSince)
	putInFolder(t, folder, envInTheFolder, editedEnvSince)
	before := folderListing(t, folder)

	if err := writeTheFolder(t, e, order, []string{"catalog"}); err != nil {
		t.Fatalf("the restore reported: %v", err)
	}

	if got := folderFile(t, folder, composeInTheFolder); got != editedSince {
		t.Errorf("the compose file in the folder was changed to %q", got)
	}
	if got := folderFile(t, folder, envInTheFolder); got != editedEnvSince {
		t.Errorf("the .env in the folder was changed to %q", got)
	}
	for _, name := range []string{composeInTheFolder, envInTheFolder} {
		info, err := os.Stat(filepath.Join(folder, name))
		if err != nil || info.Mode().Perm() != operatorsFileMode {
			t.Errorf("%s had its mode changed: %v %v", name, info, err)
		}
	}
	if after := folderListing(t, folder); after != before {
		t.Errorf("the folder held %q and now holds %q: nothing may be added or renamed aside", before, after)
	}
}

func TestARestoreOfPartOfAProjectPutsBackTheFilesThatAreMissing(t *testing.T) {
	e, order, folder := stackFolderOnThisMachine(t)

	if err := writeTheFolder(t, e, order, []string{"catalog"}); err != nil {
		t.Fatalf("the restore reported: %v", err)
	}

	if got := folderFile(t, folder, composeInTheFolder); got != backupsCompose {
		t.Errorf("the missing compose file came back as %q, not the operator's own from the backup", got)
	}
	if got := folderFile(t, folder, envInTheFolder); got != backupsEnv {
		t.Errorf("the missing .env came back as %q", got)
	}
	if names := folderListing(t, folder); strings.Contains(names, reconstructionComposeName) {
		t.Errorf("a compose file rebuilt from part of the project was written: %s", names)
	}
}

func TestARestoreOfPartOfAProjectLeavesIdenticalFilesUntouched(t *testing.T) {
	e, order, folder := stackFolderOnThisMachine(t)
	putInFolder(t, folder, composeInTheFolder, backupsCompose)
	putInFolder(t, folder, envInTheFolder, backupsEnv)
	before := folderListing(t, folder)

	if err := writeTheFolder(t, e, order, []string{"catalog"}); err != nil {
		t.Fatalf("the restore reported: %v", err)
	}

	if folderFile(t, folder, composeInTheFolder) != backupsCompose || folderFile(t, folder, envInTheFolder) != backupsEnv {
		t.Errorf("identical files were changed")
	}
	if after := folderListing(t, folder); after != before {
		t.Errorf("the folder held %q and now holds %q", before, after)
	}
}

// The other half of the contract: a restore of the whole stack still puts back
// what the stack ran from, and keeps the file that was there under another name.
func TestARestoreOfTheWholeStackStillReplacesADifferentComposeFile(t *testing.T) {
	e, order, folder := stackFolderOnThisMachine(t)
	putInFolder(t, folder, composeInTheFolder, editedSince)
	putInFolder(t, folder, envInTheFolder, editedEnvSince)

	if err := writeTheFolder(t, e, order, nil); err != nil {
		t.Fatalf("the restore reported: %v", err)
	}

	if got := folderFile(t, folder, composeInTheFolder); got != backupsCompose {
		t.Errorf("the whole-stack restore left the compose file as %q", got)
	}
	keptAside := false
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		body, readErr := os.ReadFile(filepath.Join(folder, entry.Name()))
		if readErr == nil && string(body) == editedSince {
			keptAside = true
		}
	}
	if !keptAside {
		t.Errorf("the file that was there is gone: %s", folderListing(t, folder))
	}
}
