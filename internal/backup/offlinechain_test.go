package backup

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"dockback/internal/store"
)

const (
	offlineDeleteListSuffix = ".removed.list"
	offlineRemoveStepStart  = "(cd " + offlineRestoreFolder + " && xargs -0 rm -rf -- < ../"
	offlineRemoveStepEnd    = offlineDeleteListSuffix + ")"
	offlinePathEnd          = "\x00"
	sealManifestsSetting    = "manifest.encrypt"
	canaryBesideName        = "canary-beside.txt"
	canaryContent           = "still here"
	goneName                = "gone.txt"
	keptName                = "kept.txt"
	changedName             = "changed.txt"
	addedName               = "added.txt"
	nameWithALineBreak      = "odd\nname.txt"
)

// deletingChain is a baseline and a delta that changed one file, added one and
// lists paths to remove before it is laid over the baseline.
type deletingChain struct {
	engine   *Engine
	baseline *store.Backup
	delta    *store.Backup
}

func newDeletingChain(t *testing.T, deleted ...string) deletingChain {
	t.Helper()
	e := synthEngine(t)
	baseline := mkChainGen(t, e, "fullgen00002", "", "", 0,
		map[string][]byte{keptName: []byte("K1"), changedName: []byte("C1"), goneName: []byte("G1"), nameWithALineBreak: []byte("O1")}, nil,
		idxOf(fe(keptName, 2, 100), fe(changedName, 2, 100), fe(goneName, 2, 100), fe(nameWithALineBreak, 2, 100)), nil)
	delta := mkChainGen(t, e, "deltagen0002", baseline.ID, baseline.CipherSHA256, 1,
		map[string][]byte{changedName: []byte("C2"), addedName: []byte("A1")}, nil,
		idxOf(fe(keptName, 2, 100), fe(changedName, 2, 200), fe(addedName, 2, 200)), deleted)
	return deletingChain{engine: e, baseline: baseline, delta: delta}
}

func (c deletingChain) copiedOut(t *testing.T) string {
	t.Helper()
	return copyGenerationsOut(t, c.engine, c.baseline, c.delta)
}

func manifestBeside(folder string, generation *store.Backup) string {
	return filepath.Join(folder, filepath.Base(generation.StorageKey)+sidecarManifest)
}

// withMoreToDelete is a generation's manifest with paths added to its delete
// list, as somebody who holds no key can write it.
func withMoreToDelete(t *testing.T, generation *store.Backup, added ...string) []byte {
	t.Helper()
	man := manifestOf(t, generation)
	man.Deleted = append(man.Deleted, added...)
	changed, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	return changed
}

func plantCanary(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(canaryContent), 0o600); err != nil {
		t.Fatal(err)
	}
}

func canaryIsThere(path string) bool {
	found, err := os.ReadFile(path)
	return err == nil && string(found) == canaryContent
}

// deleteListOf returns the paths of the one delete list the tool wrote.
func deleteListOf(t *testing.T, recovered string) []string {
	t.Helper()
	lists, err := filepath.Glob(filepath.Join(recovered, "*"+offlineDeleteListSuffix))
	if err != nil || len(lists) != 1 {
		t.Fatalf("the tool wrote %d delete lists, and one was expected (%v)", len(lists), err)
	}
	body, err := os.ReadFile(lists[0])
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(body), offlinePathEnd), offlinePathEnd)
}

// followOrder runs every step of an order, and fails on a step that is neither
// a tar extraction nor the removal of a delete list's paths: this test runs
// what it is given.
func followOrder(t *testing.T, recovered string) {
	t.Helper()
	order, err := os.ReadFile(filepath.Join(recovered, offlineOrderName))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(recovered, offlineRestoreFolder), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(order), "\n") {
		step, indented := strings.CutPrefix(line, offlineStepIndent)
		if !indented || strings.HasPrefix(step, offlineNoteMarker) {
			continue
		}
		removes := strings.HasPrefix(step, offlineRemoveStepStart) && strings.HasSuffix(step, offlineRemoveStepEnd)
		if !removes && !strings.HasPrefix(step, offlineExtractCommand) {
			t.Fatalf("the order holds a step this test does not run: %q", step)
		}
		follow := exec.Command("bash", "-c", "set -o pipefail; "+step)
		follow.Dir = recovered
		if output, followErr := follow.CombinedOutput(); followErr != nil {
			t.Fatalf("the step %q failed: %v\n%s\nthe whole order:\n%s", step, followErr, output, order)
		}
	}
}

// SP-2: the tool took a chain's manifests as it found them. They lie beside the
// archives in the clear, so whoever could write to a destination chose the
// paths that the tool's order removes, and the order asks to be run as root.
func TestTheOfflineToolFollowsNoManifestThatDockBackDidNotSign(t *testing.T) {
	requireOfflinePrograms(t)
	elsewhere := filepath.Join(t.TempDir(), "canary-elsewhere.txt")
	cases := []struct {
		what   string
		change func(t *testing.T, chain deletingChain, folder string)
	}{
		{"paths were added to the delta's delete list", func(t *testing.T, chain deletingChain, folder string) {
			changed := withMoreToDelete(t, chain.delta, "../"+canaryBesideName, elsewhere)
			if err := os.WriteFile(manifestBeside(folder, chain.delta), changed, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"the baseline's manifest was changed", func(t *testing.T, chain deletingChain, folder string) {
			changed := withMoreToDelete(t, chain.baseline, elsewhere)
			if err := os.WriteFile(manifestBeside(folder, chain.baseline), changed, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"the delta's signature was left behind", func(t *testing.T, chain deletingChain, folder string) {
			if err := os.Remove(filepath.Join(folder, filepath.Base(chain.delta.StorageKey)+sidecarSignature)); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.what, func(t *testing.T) {
			chain := newDeletingChain(t, goneName)
			folder := chain.copiedOut(t)
			c.change(t, chain, folder)

			recovered, output, err := offlineChain(t, chain.engine, folder, chain.delta)
			if err == nil {
				t.Errorf("the tool resolved the chain:\n%s", output)
			}
			if _, statErr := os.Stat(recovered); !os.IsNotExist(statErr) {
				t.Errorf("the tool wrote to %s although it refused the chain (%v)", recovered, statErr)
			}
		})
	}
}

// A destination that seals its manifests holds none in the clear. One placed
// beside a sealed manifest is not DockBack's, and the sealed one is. The planted
// one names a file the chain keeps: a path inside the folder being restored is
// one the list would carry if that manifest were followed.
func TestTheOfflineToolTakesTheSealedManifestOverOneInTheClearBesideIt(t *testing.T) {
	requireOfflinePrograms(t)
	chain := newDeletingChain(t, goneName)
	if err := chain.engine.Store.SetSetting(sealManifestsSetting, "true"); err != nil {
		t.Fatal(err)
	}
	folder := chain.copiedOut(t)
	if _, err := os.Stat(manifestBeside(folder, chain.delta)); !os.IsNotExist(err) {
		t.Fatalf("the test is void: a manifest in the clear lies beside the sealed one (%v)", err)
	}
	if err := os.WriteFile(manifestBeside(folder, chain.delta), withMoreToDelete(t, chain.delta, keptName), 0o600); err != nil {
		t.Fatal(err)
	}

	recovered, output, err := offlineChain(t, chain.engine, folder, chain.delta)
	if err != nil {
		t.Fatalf("the offline tool failed: %v\n%s", err, output)
	}
	if listed := deleteListOf(t, recovered); fmt.Sprint(listed) != fmt.Sprint([]string{goneName}) {
		t.Errorf("the delete list is %q, not the sealed manifest's own", listed)
	}
}

// The list is DockBack's own here, signed, and still holds what no backup
// writes. The tool leaves those paths out, as DockBack's restore does, and a
// name with a line break stays one path instead of becoming two.
func TestTheOfflineOrderRemovesOnlyWhatLiesInsideTheRestoredFolder(t *testing.T) {
	requireOfflinePrograms(t)
	elsewhere := filepath.Join(t.TempDir(), "canary-elsewhere.txt")
	lineBreakThenElsewhere := "odd\n" + elsewhere
	chain := newDeletingChain(t,
		goneName, nameWithALineBreak, lineBreakThenElsewhere,
		"../"+canaryBesideName, elsewhere, "nested/../../"+canaryBesideName, "")
	folder := chain.copiedOut(t)

	recovered, output, err := offlineChain(t, chain.engine, folder, chain.delta)
	if err != nil {
		t.Fatalf("the offline tool failed: %v\n%s", err, output)
	}
	inside := []string{goneName, nameWithALineBreak, lineBreakThenElsewhere}
	if listed := deleteListOf(t, recovered); fmt.Sprint(listed) != fmt.Sprint(inside) {
		t.Errorf("the delete list is %q, not %q", listed, inside)
	}
	const leftOut = "4 path(s)"
	if !strings.Contains(string(output), leftOut) {
		t.Errorf("the tool did not say that it left %s out:\n%s", leftOut, output)
	}

	beside := filepath.Join(recovered, canaryBesideName)
	plantCanary(t, beside)
	plantCanary(t, elsewhere)
	followOrder(t, recovered)

	wanted := map[string]string{keptName: "K1", changedName: "C2", addedName: "A1"}
	if found := filesUnder(t, filepath.Join(recovered, offlineRestoreFolder)); fmt.Sprint(found) != fmt.Sprint(wanted) {
		t.Errorf("following the order gave %v, not %v", found, wanted)
	}
	if !canaryIsThere(beside) || !canaryIsThere(elsewhere) {
		t.Errorf("following the order removed a file outside the folder being restored (beside it: %v, elsewhere: %v)",
			canaryIsThere(beside), canaryIsThere(elsewhere))
	}
}
