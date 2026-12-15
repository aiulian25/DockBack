package backup

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// DBC-002. store.UpdateBackup saves a whole row from the copy its caller holds, and
// that is how a scrub that ended late used to take back a copy sent meanwhile, a
// failed verdict, a re-wrapped key. It stays for tests to seed a catalog with.
// Shipped code saves through the writes that name the fields they own.
func TestShippedCodeNeverSavesAWholeBackupRow(t *testing.T) {
	const (
		repositoryRoot = "../.."
		wholeRowSave   = ".UpdateBackup("
		testSuffix     = "_test.go"
		goSuffix       = ".go"
	)
	shipped := []string{filepath.Join(repositoryRoot, "main.go")}
	err := filepath.WalkDir(filepath.Join(repositoryRoot, "internal"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && strings.HasSuffix(path, goSuffix) && !strings.HasSuffix(path, testSuffix) {
			shipped = append(shipped, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range shipped {
		source, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(source), wholeRowSave) {
			t.Errorf("%s saves a whole backup row: use the store write for the fields it owns", path)
		}
	}
}
