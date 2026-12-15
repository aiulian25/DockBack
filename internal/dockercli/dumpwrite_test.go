package dockercli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The dump a restore writes back goes through the helper's shell, which the
// daemon starts with the umask 0000. These run that script here, under the
// same umask, as a user that is not root: what it makes and what it refuses
// are the same here. Whose the dump is can only be seen where a helper runs as
// root (dumpwrite_docker_test.go).

const (
	// startedAsExecStartsIt runs the rest of its arguments under the umask the
	// daemon gives a process it runs by exec.
	startedAsExecStartsIt  = `umask 000; exec "$@"`
	nameOfTheStarter       = "as-exec-starts-it"
	contentOfARestoredDump = "REDIS0011 a restored snapshot\n"
	contentOfALinksFile    = "not the dump\n"
	nameOfADump            = "dump.rdb"
	folderMadeForTheDump   = "made/for/it"
	fileALinkPointsAt      = "elsewhere"
	fileNoLinkMayMake      = "nowhere"
	folderOfALinkTo        = "link-to-"
	markerOfANameThatRan   = "ran"
	modeOfARestoredDump    = 0o600
	modeOfAFolderItMakes   = 0o700
	modeOfALinksFile       = 0o640
	// changeOfOwnerOnTheFileItself is how the script changes the dump's owner:
	// on the file, and never on what a link put in its place points at.
	changeOfOwnerOnTheFileItself = "chown -h "
)

// writeTheDumpAsExecWould runs the helper's command for destPath here, with
// the dump on its stdin, and returns what it said.
func writeTheDumpAsExecWould(t *testing.T, destPath, dump string) (string, error) {
	t.Helper()
	asExecStartsIt := append([]string{"-c", startedAsExecStartsIt, nameOfTheStarter}, writeDumpCommand(destPath)...)
	run := exec.Command("sh", asExecStartsIt...)
	run.Stdin = strings.NewReader(dump)
	said, err := run.CombinedOutput()
	return string(said), err
}

func modeOf(t *testing.T, name string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(name)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func contentOf(t *testing.T, name string) string {
	t.Helper()
	content, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func TestARestoredDumpAndEveryFolderMadeForItAreOpenToTheirOwnerAlone(t *testing.T) {
	root := t.TempDir()
	dump := filepath.Join(root, folderMadeForTheDump, nameOfADump)
	if said, err := writeTheDumpAsExecWould(t, dump, contentOfARestoredDump); err != nil {
		t.Fatalf("the dump was not written: %v %s", err, said)
	}
	if got := contentOf(t, dump); got != contentOfARestoredDump {
		t.Errorf("the dump holds %q", got)
	}
	if got := modeOf(t, dump); got != modeOfARestoredDump {
		t.Errorf("the dump has the mode %o, want %o", got, modeOfARestoredDump)
	}
	for folder := filepath.Dir(dump); folder != root; folder = filepath.Dir(folder) {
		if got := modeOf(t, folder); got != modeOfAFolderItMakes {
			t.Errorf("%s was made with the mode %o, want %o", folder, got, modeOfAFolderItMakes)
		}
	}
}

// The data folder is emptied before the dump is written, so the dump is new. A
// link where it goes was put there by something else, and is not followed:
// neither to a file that is there, nor to make one that is not.
func TestARestoredDumpIsNotWrittenThroughALink(t *testing.T) {
	root := t.TempDir()
	elsewhere := filepath.Join(root, fileALinkPointsAt)
	if err := os.WriteFile(elsewhere, []byte(contentOfALinksFile), modeOfALinksFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(elsewhere, modeOfALinksFile); err != nil {
		t.Fatal(err)
	}
	nowhere := filepath.Join(root, fileNoLinkMayMake)
	for _, pointsAt := range []string{elsewhere, nowhere} {
		folder := filepath.Join(root, folderOfALinkTo+filepath.Base(pointsAt))
		if err := os.Mkdir(folder, modeOfAFolderItMakes); err != nil {
			t.Fatal(err)
		}
		dump := filepath.Join(folder, nameOfADump)
		if err := os.Symlink(pointsAt, dump); err != nil {
			t.Fatal(err)
		}
		if _, err := writeTheDumpAsExecWould(t, dump, contentOfARestoredDump); err == nil {
			t.Errorf("the dump was written through a link to %s", pointsAt)
		}
	}
	if got := contentOf(t, elsewhere); got != contentOfALinksFile {
		t.Errorf("the file a link points at holds %q", got)
	}
	if got := modeOf(t, elsewhere); got != modeOfALinksFile {
		t.Errorf("the file a link points at has the mode %o now", got)
	}
	if _, err := os.Lstat(nowhere); err == nil {
		t.Error("a file was made where a link pointed")
	}
}

func TestTheDumpsPathIsANameToTheHelpersShell(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, markerOfANameThatRan)
	hostile := filepath.Join(root, "data $(touch "+marker+") `touch "+marker+"` 'q' \"d\"")
	dump := filepath.Join(hostile, nameOfADump)
	if said, err := writeTheDumpAsExecWould(t, dump, contentOfARestoredDump); err != nil {
		t.Fatalf("the dump was not written: %v %s", err, said)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the folder's name was run as a command")
	}
	if got := contentOf(t, dump); got != contentOfARestoredDump {
		t.Errorf("the dump holds %q", got)
	}
}

// Between the making of the dump and the change of its owner, whatever else
// writes the folder could put a link in its place. That cannot be made to
// happen on demand, so the command is read instead.
func TestTheOwnerOfARestoredDumpIsChangedOnTheFileItself(t *testing.T) {
	if !strings.Contains(writeDumpScript, changeOfOwnerOnTheFileItself) {
		t.Errorf("the script changes the dump's owner otherwise than with %q:\n%s", changeOfOwnerOnTheFileItself, writeDumpScript)
	}
}
