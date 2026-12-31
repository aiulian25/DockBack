package backup

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"dockback/internal/store"
)

const (
	largeDeltaBytes        = 4 << 20
	fileSizeLimitKilobytes = "1024"
	// The limit is set in a shell of its own so that it holds for the tool and
	// for any decoder it starts, and for nothing else in the test.
	underAFileSizeLimit = `ulimit -f "$1"; shift; exec python3 "$@"`
	stagingMark         = ".part-"
	orderWriteFull      = "full"
	orderWriteInterrupt = "interrupt"
	usedFolderRefusal   = "already holds files"
	nothingLeftMessage  = "Nothing was left in"
	// Loads the tool as a module and makes the write of the order fail, which is
	// the last write of a chain: every tar is complete by then.
	failingOrderDriver = `
import builtins, importlib.util, sys
tool, failure = sys.argv[1], sys.argv[2]
spec = importlib.util.spec_from_file_location("recover", tool)
recover = importlib.util.module_from_spec(spec)
spec.loader.exec_module(recover)
real_open = builtins.open
def refusing(path, mode="r", *rest, **named):
    writes_the_order = str(path).endswith(recover.ORDER_FILE) and "w" in mode
    if writes_the_order and failure == "full":
        raise OSError(28, "No space left on device")
    if writes_the_order:
        raise KeyboardInterrupt()
    return real_open(path, mode, *rest, **named)
builtins.open = refusing
sys.argv = [tool] + sys.argv[3:]
recover.main()
`
)

type largeChain struct {
	engine   *Engine
	baseline *store.Backup
	delta    *store.Backup
}

// newLargeChain is a small baseline and a delta whose one file is larger than
// the file size limit the failing run is given.
func newLargeChain(t *testing.T) largeChain {
	t.Helper()
	e := synthEngine(t)
	baseline := mkChainGen(t, e, "fullgen00001", "", "", 0,
		map[string][]byte{"a.txt": []byte("A1")}, nil, idxOf(fe("a.txt", 2, 100)), nil)
	large := make([]byte, largeDeltaBytes)
	if _, err := rand.Read(large); err != nil {
		t.Fatal(err)
	}
	delta := mkChainGen(t, e, "largegen0001", baseline.ID, baseline.CipherSHA256, 1,
		map[string][]byte{"large.bin": large}, nil,
		idxOf(fe("a.txt", 2, 100), fe("large.bin", largeDeltaBytes, 200)), nil)
	return largeChain{engine: e, baseline: baseline, delta: delta}
}

func chainArguments(t *testing.T, e *Engine, folder string, tip *store.Backup, recovered string) []string {
	t.Helper()
	keyFile := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(keyFile, []byte(hex.EncodeToString(e.Key)), 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{"--key", "@" + keyFile, "--in", archiveIn(folder, tip), "--apply-chain", folder, "--out", recovered}
}

func requireNoStagingBeside(t *testing.T, recovered string) {
	t.Helper()
	beside, err := os.ReadDir(filepath.Dir(recovered))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range beside {
		if strings.Contains(entry.Name(), stagingMark) {
			t.Errorf("the failed run left %s behind", entry.Name())
		}
	}
}

// OFF-C: the tool wrote each tar straight into the output folder, so a write
// that failed in the second generation left the first one there, looking like
// a result.
func TestAChainWhoseSecondTarCannotBeWrittenLeavesNoOutput(t *testing.T) {
	requireOfflinePrograms(t)
	chain := newLargeChain(t)
	folder := copyGenerationsOut(t, chain.engine, chain.baseline, chain.delta)
	recovered := filepath.Join(t.TempDir(), "recovered")
	arguments := chainArguments(t, chain.engine, folder, chain.delta, recovered)
	tool, err := filepath.Abs(offlineToolPath)
	if err != nil {
		t.Fatal(err)
	}

	limited := exec.Command("bash", append([]string{"-c", underAFileSizeLimit, "bash", fileSizeLimitKilobytes, tool}, arguments...)...)
	output, err := limited.CombinedOutput()
	if err == nil {
		t.Fatalf("the test is void: the limit did not stop the second tar:\n%s", output)
	}
	if !strings.Contains(string(output), "Decrypting "+chain.delta.ID) {
		t.Fatalf("the test is void: the run failed before the second generation:\n%s", output)
	}
	if !strings.Contains(string(output), nothingLeftMessage) {
		t.Errorf("the failure does not say that nothing was left:\n%s", output)
	}
	requireNothingWritten(t, recovered)
	requireNoStagingBeside(t, recovered)

	retried, err := exec.Command("python3", append([]string{tool}, arguments...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("the retry failed: %v\n%s", err, retried)
	}
	written := filesUnder(t, recovered)
	if len(written) != 3 {
		t.Errorf("the retry wrote %d files, not two tars and the order", len(written))
	}
	if _, has := written[offlineOrderName]; !has {
		t.Errorf("the retry wrote no order")
	}
	requireNoStagingBeside(t, recovered)
}

func TestAChainWhoseOrderCannotBeWrittenLeavesNoOutput(t *testing.T) {
	requireOfflinePrograms(t)
	for _, failure := range []string{orderWriteFull, orderWriteInterrupt} {
		t.Run(failure, func(t *testing.T) {
			chain := newQuietChain(t)
			folder := copyGenerationsOut(t, chain.engine, chain.baseline, chain.quiet, chain.later)
			recovered := filepath.Join(t.TempDir(), "recovered")
			arguments := chainArguments(t, chain.engine, folder, chain.later, recovered)
			tool, err := filepath.Abs(offlineToolPath)
			if err != nil {
				t.Fatal(err)
			}

			driven := exec.Command("python3", append([]string{"-c", failingOrderDriver, tool, failure}, arguments...)...)
			output, err := driven.CombinedOutput()
			if err == nil {
				t.Fatalf("the test is void: the order was written:\n%s", output)
			}
			if !strings.Contains(string(output), "Decrypting "+chain.later.ID) {
				t.Fatalf("the test is void: the run failed before the last generation:\n%s", output)
			}
			requireNothingWritten(t, recovered)
			requireNoStagingBeside(t, recovered)
		})
	}
}

func TestAChainIsNotWrittenIntoAFolderThatHoldsAnEarlierResult(t *testing.T) {
	requireOfflinePrograms(t)
	chain := newQuietChain(t)
	folder := copyGenerationsOut(t, chain.engine, chain.baseline, chain.quiet, chain.later)
	recovered, output, err := offlineChain(t, chain.engine, folder, chain.later)
	if err != nil {
		t.Fatalf("the offline tool failed: %v\n%s", err, output)
	}
	first := filesUnder(t, recovered)

	arguments := chainArguments(t, chain.engine, folder, chain.later, recovered)
	again, err := exec.Command("python3", append([]string{offlineToolPath}, arguments...)...).CombinedOutput()
	if err == nil {
		t.Fatalf("the tool wrote into a folder that held a result:\n%s", again)
	}
	if !strings.Contains(string(again), usedFolderRefusal) {
		t.Errorf("the refusal does not say why:\n%s", again)
	}
	if fmt.Sprint(filesUnder(t, recovered)) != fmt.Sprint(first) {
		t.Errorf("the earlier result was changed by the refused run")
	}
	requireNoStagingBeside(t, recovered)
}

func TestAChainIsWrittenIntoAnEmptyFolderThatAlreadyExists(t *testing.T) {
	requireOfflinePrograms(t)
	chain := newQuietChain(t)
	folder := copyGenerationsOut(t, chain.engine, chain.baseline, chain.quiet, chain.later)
	recovered := filepath.Join(t.TempDir(), "recovered")
	if err := os.Mkdir(recovered, 0o755); err != nil {
		t.Fatal(err)
	}
	arguments := chainArguments(t, chain.engine, folder, chain.later, recovered)
	output, err := exec.Command("python3", append([]string{offlineToolPath}, arguments...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("the offline tool failed: %v\n%s", err, output)
	}
	if _, err := os.Stat(filepath.Join(recovered, offlineOrderName)); err != nil {
		t.Errorf("no order in the folder: %v", err)
	}
	requireNoStagingBeside(t, recovered)
}
