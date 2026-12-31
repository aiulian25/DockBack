package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"dockback/internal/storage"
	"dockback/internal/store"
)

const (
	offlineToolPath       = "../../scripts/dockback-recover.py"
	offlineOrderName      = "APPLY_ORDER.txt"
	offlineRestoreFolder  = "RESTORE_DIR"
	offlineStepIndent     = "     "
	offlineNoteMarker     = "#"
	offlineExtractCommand = "tar "
	storedChainPrefix     = "node/app/"
)

// quietChain is a baseline, a delta taken when no file had changed since it,
// and a later delta on top of that one: b changed and c added.
type quietChain struct {
	engine   *Engine
	baseline *store.Backup
	quiet    *store.Backup
	later    *store.Backup
}

// payloadWhenNothingChanged is the delta member exactly as a capture spools it
// for an empty list of changed files.
func payloadWhenNothingChanged(t *testing.T, e *Engine) []byte {
	t.Helper()
	spooled := filepath.Join(t.TempDir(), volumeDeltaMember)
	if _, err := e.spoolVolumeTarFiles(context.Background(), nil, "", nil, spooled); err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(spooled)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func newQuietChain(t *testing.T) quietChain {
	t.Helper()
	e := synthEngine(t)
	unchanged := idxOf(fe("a.txt", 2, 100), fe("b.txt", 2, 100))
	baseline := mkChainGen(t, e, "fullgen00001", "", "", 0,
		map[string][]byte{"a.txt": []byte("A1"), "b.txt": []byte("B1")}, nil, unchanged, nil)
	quiet := storeChainGen(t, e, "quietgen0001", baseline.ID, baseline.CipherSHA256, 1,
		payloadWhenNothingChanged(t, e), unchanged, nil)
	later := mkChainGen(t, e, "latergen0001", quiet.ID, quiet.CipherSHA256, 2,
		map[string][]byte{"b.txt": []byte("B2"), "c.txt": []byte("C1")}, nil,
		idxOf(fe("a.txt", 2, 100), fe("b.txt", 2, 200), fe("c.txt", 2, 200)), nil)
	return quietChain{engine: e, baseline: baseline, quiet: quiet, later: later}
}

func manifestOf(t *testing.T, b *store.Backup) *Manifest {
	t.Helper()
	man := &Manifest{}
	if err := unmarshal(b.ManifestJSON, man); err != nil {
		t.Fatal(err)
	}
	return man
}

// laidBy runs one generation through the restore's payload step and returns
// what was handed to the extractor: nil when nothing was.
func laidBy(t *testing.T, e *Engine, generation *store.Backup) (handed map[string]string, changedNothing bool) {
	t.Helper()
	changedNothing, err := e.layGenerationPayload(context.Background(), generation, manifestOf(t, generation), "", func(payload io.Reader) error {
		handed = map[string]string{}
		members := tar.NewReader(payload)
		for {
			header, nextErr := members.Next()
			if nextErr == io.EOF {
				return nil
			}
			if nextErr != nil {
				return nextErr
			}
			body, readErr := io.ReadAll(members)
			if readErr != nil {
				return readErr
			}
			handed[cleanEntryName(header.Name)] = string(body)
		}
	})
	if err != nil {
		t.Fatalf("generation %s: %v", generation.ID, err)
	}
	return handed, changedNothing
}

// DP-2: a delta taken when nothing had changed holds a zero-byte payload. The
// restore piped it into tar, which reads an empty stream as a damaged archive,
// so that delta and every later one in its chain could not be restored.
func TestADeltaThatChangedNoFilesIsNotHandedToTar(t *testing.T) {
	chain := newQuietChain(t)

	handed, changedNothing := laidBy(t, chain.engine, chain.quiet)
	if handed != nil {
		t.Errorf("the empty payload was handed to the extractor: %v", handed)
	}
	if !changedNothing {
		t.Error("the restore was not told that this generation changed nothing")
	}
}

func TestTheGenerationsAroundAQuietDeltaAreStillLaidDown(t *testing.T) {
	chain := newQuietChain(t)
	wanted := []struct {
		generation *store.Backup
		files      map[string]string
	}{
		{chain.baseline, map[string]string{"a.txt": "A1", "b.txt": "B1"}},
		{chain.later, map[string]string{"b.txt": "B2", "c.txt": "C1"}},
	}
	for _, want := range wanted {
		handed, changedNothing := laidBy(t, chain.engine, want.generation)
		if fmt.Sprint(handed) != fmt.Sprint(want.files) {
			t.Errorf("generation %s handed over %v, not %v", want.generation.ID, handed, want.files)
		}
		if changedNothing {
			t.Errorf("generation %s was reported as having changed nothing", want.generation.ID)
		}
	}
}

// An empty payload is ordinary only for a delta. A full backup that holds no
// bytes is damaged, and must still reach tar so that its restore fails.
func TestAFullBackupWithAnEmptyPayloadStillReachesTar(t *testing.T) {
	e := synthEngine(t)
	emptied := storeChainGen(t, e, "emptyfull001", "", "", 0, nil, idxOf(), nil)

	reached := false
	changedNothing, err := e.layGenerationPayload(context.Background(), emptied, manifestOf(t, emptied), "", func(io.Reader) error {
		reached = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reached || changedNothing {
		t.Errorf("reached the extractor: %v, reported as having changed nothing: %v", reached, changedNothing)
	}
}

func TestADrillPutsTogetherAChainWithAQuietDelta(t *testing.T) {
	chain := newQuietChain(t)
	wanted := []struct {
		tip   *store.Backup
		files map[string]string
	}{
		{chain.quiet, map[string]string{"a.txt": "A1", "b.txt": "B1"}},
		{chain.later, map[string]string{"a.txt": "A1", "b.txt": "B2", "c.txt": "C1"}},
	}
	for _, want := range wanted {
		merged, err := chain.engine.materializeChainVolumes(context.Background(), want.tip, manifestOf(t, want.tip))
		if err != nil {
			t.Fatalf("tip %s: %v", want.tip.ID, err)
		}
		files, _ := readTar(t, merged)
		os.Remove(merged)
		if fmt.Sprint(files) != fmt.Sprint(want.files) {
			t.Errorf("tip %s was put together as %v, not %v", want.tip.ID, files, want.files)
		}
	}
}

func TestOneFileIsReadThroughAQuietDelta(t *testing.T) {
	chain := newQuietChain(t)
	var found bytes.Buffer
	if err := chain.engine.ExtractOne(context.Background(), chain.later, "", "a.txt", &found); err != nil {
		t.Fatal(err)
	}
	if found.String() != "A1" {
		t.Errorf("read %q, not the baseline's file", found.String())
	}
}

// requireOfflinePrograms skips a test on a machine that lacks what the offline
// tool's order is followed with.
func requireOfflinePrograms(t *testing.T) {
	t.Helper()
	for _, program := range []string{"python3", "zstd", "tar", "bash", "xargs"} {
		if _, err := exec.LookPath(program); err != nil {
			t.Skipf("%s is not installed, and the offline tool's order is followed with it", program)
		}
	}
}

// copyGenerationsOut puts these generations' archives and their manifests in one
// folder, the way a destination's files reach someone who recovers without DockBack.
func copyGenerationsOut(t *testing.T, e *Engine, generations ...*store.Backup) string {
	t.Helper()
	ctx := context.Background()
	for _, generation := range generations {
		if err := e.writeManifestSidecar(ctx, e.Storage, generation.StorageKey, []byte(generation.ManifestJSON)); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := storage.ListKeys(ctx, e.Storage, storedChainPrefix)
	if err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	for _, key := range keys {
		stored, getErr := e.Storage.Get(ctx, key)
		if getErr != nil {
			t.Fatal(getErr)
		}
		body, readErr := io.ReadAll(stored)
		stored.Close()
		if readErr != nil {
			t.Fatal(readErr)
		}
		if writeErr := os.WriteFile(filepath.Join(folder, filepath.Base(key)), body, 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	return folder
}

// offlineChain has the offline tool resolve the chain that ends in tip from the
// files in folder, and returns where the tool was told to write and what it said.
func offlineChain(t *testing.T, e *Engine, folder string, tip *store.Backup, extraFlags ...string) (recovered string, output []byte, err error) {
	t.Helper()
	keyFile := filepath.Join(t.TempDir(), "master.key")
	if writeErr := os.WriteFile(keyFile, []byte(hex.EncodeToString(e.Key)), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	recovered = filepath.Join(t.TempDir(), "recovered")
	tool := exec.Command("python3", offlineToolPath, "--key", "@"+keyFile,
		"--in", filepath.Join(folder, filepath.Base(tip.StorageKey)), "--apply-chain", folder, "--out", recovered)
	tool.Args = append(tool.Args, extraFlags...)
	output, err = tool.CombinedOutput()
	return recovered, output, err
}

// extractStepsOf returns the commands an order asks for, and fails on any that
// is not a tar extraction: this test runs what it is given.
func extractStepsOf(t *testing.T, order string) []string {
	t.Helper()
	var steps []string
	for _, line := range strings.Split(order, "\n") {
		step, indented := strings.CutPrefix(line, offlineStepIndent)
		if !indented || strings.HasPrefix(step, offlineNoteMarker) {
			continue
		}
		if !strings.HasPrefix(step, offlineExtractCommand) {
			t.Fatalf("the order holds a step this test does not run: %q", step)
		}
		steps = append(steps, step)
	}
	return steps
}

func filesUnder(t *testing.T, folder string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, entry := range entries {
		body, readErr := os.ReadFile(filepath.Join(folder, entry.Name()))
		if readErr != nil {
			t.Fatal(readErr)
		}
		files[entry.Name()] = string(body)
	}
	return files
}

// The offline tool writes one tar step per generation. For the quiet delta that
// step failed too: "tar: This does not look like a tar archive".
func TestTheOfflineOrderForAChainWithAQuietDeltaCanBeFollowed(t *testing.T) {
	requireOfflinePrograms(t)
	chain := newQuietChain(t)
	folder := copyGenerationsOut(t, chain.engine, chain.baseline, chain.quiet, chain.later)
	recovered, output, err := offlineChain(t, chain.engine, folder, chain.later)
	if err != nil {
		t.Fatalf("the offline tool failed: %v\n%s", err, output)
	}
	order, err := os.ReadFile(filepath.Join(recovered, offlineOrderName))
	if err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(recovered, offlineRestoreFolder)
	if err := os.Mkdir(restored, 0o700); err != nil {
		t.Fatal(err)
	}
	steps := extractStepsOf(t, string(order))
	for _, step := range steps {
		follow := exec.Command("bash", "-c", "set -o pipefail; "+step)
		follow.Dir = recovered
		if output, followErr := follow.CombinedOutput(); followErr != nil {
			t.Fatalf("the step %q failed: %v\n%s\nthe whole order:\n%s", step, followErr, output, order)
		}
	}

	const generationsWithFiles = 2
	if len(steps) != generationsWithFiles {
		t.Errorf("the order extracts %d generations, and %d hold files:\n%s", len(steps), generationsWithFiles, order)
	}
	wanted := map[string]string{"a.txt": "A1", "b.txt": "B2", "c.txt": "C1"}
	if found := filesUnder(t, restored); fmt.Sprint(found) != fmt.Sprint(wanted) {
		t.Errorf("following the order gave %v, not %v", found, wanted)
	}
}
