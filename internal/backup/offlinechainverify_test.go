package backup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dockback/internal/store"
)

const (
	offlineVerifyFlag      = "--verify"
	offlineCheckedMarker   = "OK: "
	offlineMismatchMessage = "checksum MISMATCH"
	offlineNoChecksum      = "no cipher_sha256"
	offlineUnreadable      = "could not read"
	manifestChecksumField  = "cipher_sha256"
)

func archiveIn(folder string, generation *store.Backup) string {
	return filepath.Join(folder, filepath.Base(generation.StorageKey))
}

func requireNothingWritten(t *testing.T, recovered string) {
	t.Helper()
	if _, err := os.Stat(recovered); !os.IsNotExist(err) {
		t.Errorf("the tool wrote to %s although the check failed (%v)", recovered, err)
	}
}

// OFF-B: --verify with --apply-chain returned before the checksum pass, so the
// run said nothing of a check and made none.
func TestVerifyingAChainChecksEveryGeneration(t *testing.T) {
	requireOfflinePrograms(t)
	chain := newQuietChain(t)
	generations := []*store.Backup{chain.baseline, chain.quiet, chain.later}
	folder := copyGenerationsOut(t, chain.engine, generations...)

	recovered, output, err := offlineChain(t, chain.engine, folder, chain.later, offlineVerifyFlag)
	if err != nil {
		t.Fatalf("the offline tool failed: %v\n%s", err, output)
	}
	for _, generation := range generations {
		checked := offlineCheckedMarker + generation.CipherSHA256 + "  " + filepath.Base(generation.StorageKey)
		if !strings.Contains(string(output), checked) {
			t.Errorf("the tool did not report checking %s:\n%s", generation.ID, output)
		}
	}
	if _, err := os.Stat(filepath.Join(recovered, offlineOrderName)); err != nil {
		t.Errorf("a chain that passed the check was not written: %v", err)
	}
}

func TestVerifyingAChainStopsOnADamagedEarlierGenerationBeforeWriting(t *testing.T) {
	requireOfflinePrograms(t)
	chain := newQuietChain(t)
	folder := copyGenerationsOut(t, chain.engine, chain.baseline, chain.quiet, chain.later)
	damaged := archiveIn(folder, chain.baseline)
	body, err := os.ReadFile(damaged)
	if err != nil {
		t.Fatal(err)
	}
	body[len(body)-1] ^= 0xff
	if err := os.WriteFile(damaged, body, 0o600); err != nil {
		t.Fatal(err)
	}

	recovered, output, err := offlineChain(t, chain.engine, folder, chain.later, offlineVerifyFlag)
	if err == nil {
		t.Fatalf("the tool accepted a damaged baseline:\n%s", output)
	}
	if !strings.Contains(string(output), offlineMismatchMessage) || !strings.Contains(string(output), filepath.Base(damaged)) {
		t.Errorf("the refusal does not name the damaged file:\n%s", output)
	}
	requireNothingWritten(t, recovered)
}

func TestVerifyingAChainStopsWhenAManifestRecordsNoChecksum(t *testing.T) {
	requireOfflinePrograms(t)
	chain := newQuietChain(t)
	var fields map[string]any
	if err := json.Unmarshal([]byte(chain.quiet.ManifestJSON), &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, manifestChecksumField)
	withoutChecksum, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	chain.quiet.ManifestJSON = string(withoutChecksum)
	folder := copyGenerationsOut(t, chain.engine, chain.baseline, chain.quiet, chain.later)

	recovered, output, err := offlineChain(t, chain.engine, folder, chain.later, offlineVerifyFlag)
	if err == nil {
		t.Fatalf("the tool reported a check it could not make:\n%s", output)
	}
	if !strings.Contains(string(output), offlineNoChecksum) || !strings.Contains(string(output), filepath.Base(chain.quiet.StorageKey)) {
		t.Errorf("the refusal does not name the generation without a checksum:\n%s", output)
	}
	requireNothingWritten(t, recovered)

	if _, output, err := offlineChain(t, chain.engine, folder, chain.later); err != nil {
		t.Errorf("without the flag the same chain should still be recovered: %v\n%s", err, output)
	}
}

func TestVerifyingAChainStopsOnAnArchiveItCannotRead(t *testing.T) {
	requireOfflinePrograms(t)
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	chain := newQuietChain(t)
	folder := copyGenerationsOut(t, chain.engine, chain.baseline, chain.quiet, chain.later)
	unreadable := archiveIn(folder, chain.quiet)
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatal(err)
	}

	recovered, output, err := offlineChain(t, chain.engine, folder, chain.later, offlineVerifyFlag)
	if err == nil {
		t.Fatalf("the tool passed an archive it could not read:\n%s", output)
	}
	if !strings.Contains(string(output), offlineUnreadable) || !strings.Contains(string(output), filepath.Base(unreadable)) {
		t.Errorf("the refusal does not name the unreadable file:\n%s", output)
	}
	if strings.Contains(string(output), "Traceback") {
		t.Errorf("the tool ended in a traceback:\n%s", output)
	}
	requireNothingWritten(t, recovered)
}
