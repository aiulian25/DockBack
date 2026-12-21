package backup

import (
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The offline tool names its output after the archive and prints commands for
// the operator to copy. Anyone who can write to the backup storage can rename an
// archive and its sidecars, and the name went into those commands bare: pasting
// one ran whatever the name held (hosted finding
// acf_0a7176128ccc71d1eb6591d46da88060).

const (
	payloadCanary       = "PAYLOAD-RAN"
	commandLineListing  = "List contents:"
	commandLineExtract  = "Extract all:"
	recoveredTarSuffix  = ".tar"
	hostileArchiveStem  = "x$(touch " + payloadCanary + ")"
	optionArchiveStem   = "-x"
	archiveSuffixOnDisk = ".dback"
)

// renameArchive gives an archive, and every sidecar named after it, a new stem.
func renameArchive(t *testing.T, folder, archiveName, stem string) string {
	t.Helper()
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	renamed := stem + archiveSuffixOnDisk
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, archiveName) {
			continue
		}
		target := renamed + strings.TrimPrefix(name, archiveName)
		if err := os.Rename(filepath.Join(folder, name), filepath.Join(folder, target)); err != nil {
			t.Fatal(err)
		}
	}
	return renamed
}

// printedCommands is what the tool prints after a label, one command per label.
func printedCommands(t *testing.T, output string) []string {
	t.Helper()
	var commands []string
	for _, line := range strings.Split(output, "\n") {
		for _, label := range []string{commandLineListing, commandLineExtract} {
			if rest, found := strings.CutPrefix(line, label); found {
				commands = append(commands, strings.TrimSpace(rest))
			}
		}
	}
	if len(commands) != 2 {
		t.Fatalf("want the two printed commands, got %v in:\n%s", commands, output)
	}
	return commands
}

func TestThePrintedRecoveryCommandsRunNothingAHostileNameHolds(t *testing.T) {
	requireOfflinePrograms(t)
	e := synthEngine(t)
	generation := mkChainGen(t, e, "fullgen00001", "", "", 0,
		map[string][]byte{"a.txt": []byte("A1")}, nil, idxOf(fe("a.txt", 2, 100)), nil)
	keyFile := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(keyFile, []byte(hex.EncodeToString(e.Key)), 0o600); err != nil {
		t.Fatal(err)
	}

	tool, err := filepath.Abs(offlineToolPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stem := range []string{hostileArchiveStem, optionArchiveStem} {
		folder := copyGenerationsOut(t, e, generation)
		archive := renameArchive(t, folder, filepath.Base(generation.StorageKey), stem)
		recovery := exec.Command("python3", tool, "--key", "@"+keyFile, "--in="+archive)
		recovery.Dir = folder
		output, err := recovery.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: the recovery failed: %v\n%s", stem, err, output)
		}
		if _, err := os.Stat(filepath.Join(folder, stem+recoveredTarSuffix)); err != nil {
			t.Fatalf("%s: the recovered tar is not where the name says: %v", stem, err)
		}
		for _, command := range printedCommands(t, string(output)) {
			pasted := exec.Command("bash", "-c", command)
			pasted.Dir = folder
			if result, err := pasted.CombinedOutput(); err != nil {
				t.Errorf("%s: the printed %q does not work as pasted: %v\n%s", stem, command, err, result)
			}
		}
		if _, err := os.Stat(filepath.Join(folder, payloadCanary)); err == nil {
			t.Fatalf("%s: pasting the printed commands ran the archive name's payload", stem)
		}
	}
}
