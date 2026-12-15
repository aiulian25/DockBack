package backup

import (
	"context"
	"strings"
	"testing"

	"dockback/internal/store"
)

// A write-only backup's contents are read only while a restore holds its offline
// key. The next scrub has no key and can weigh the stored bytes alone, and it used
// to save its report over the one that said the contents were read. The backup
// went back to "never read", and retention went back to holding an older backup
// for it. These tests hold a keyless scrub to keeping what an earlier read found,
// for as long as the stored bytes are the ones that were read.

func (f *sealedFixture) afterThatRestoreEnded() {
	f.engine.restorePriv.Store(nil)
}

// readWithItsOwnKey scrubs the backup while a restore holds its key, which reads
// the contents through, and returns that scrub's report.
func (f *sealedFixture) readWithItsOwnKey(t *testing.T) *VerificationReport {
	t.Helper()
	f.whileARestoreHolds(f.ownKey)
	report := f.scrub(t)
	f.afterThatRestoreEnded()
	if !report.OK || !report.readTheContents() {
		t.Fatalf("the fixture's read did not read the contents: %s", report.Summary())
	}
	return report
}

func (f *sealedFixture) storedReport(t *testing.T) *VerificationReport {
	t.Helper()
	report := &VerificationReport{}
	if err := unmarshal(f.catalogRow(t, sealedBackupID).VerificationJSON, report); err != nil {
		t.Fatal(err)
	}
	return report
}

// revise changes the backup's catalog row as change says and saves it.
func (f *sealedFixture) revise(t *testing.T, change func(row *store.Backup)) {
	t.Helper()
	row := f.catalogRow(t, sealedBackupID)
	change(row)
	if err := f.engine.Store.UpdateBackup(row); err != nil {
		t.Fatal(err)
	}
}

func infoOf(report *VerificationReport, name string) string {
	for _, check := range report.Checks {
		if check.Name == name {
			return check.Info
		}
	}
	return ""
}

func TestAKeylessScrubKeepsWhatAnEarlierReadFound(t *testing.T) {
	keyless := []struct {
		name string
		hold func(f *sealedFixture)
	}{
		{"no restore holds a key", func(*sealedFixture) {}},
		{"a restore holds another keypair's key", func(f *sealedFixture) { f.whileARestoreHolds(f.foreignKey) }},
	}
	for _, situation := range keyless {
		t.Run(situation.name, func(t *testing.T) {
			fixture := newSealedFixture(t)
			read := fixture.readWithItsOwnKey(t)
			situation.hold(fixture)

			report := fixture.scrub(t)

			if !report.OK || outcomeOf(report, checkArchivePayload) != "passed" {
				t.Fatalf("the keyless scrub must still pass on the stored bytes: %s", report.Summary())
			}
			if report.readTheContents() {
				t.Error("the keyless scrub says it read the contents itself")
			}
			if got := outcomeOf(report, checkArchiveReadEarlier); got != "passed" {
				t.Fatalf("%s = %q, want passed: the earlier read was saved over", checkArchiveReadEarlier, got)
			}
			if kept := infoOf(report, checkArchiveReadEarlier); !strings.Contains(kept, read.At) {
				t.Errorf("the kept read says %q, want it to say when the contents were read (%s)", kept, read.At)
			}
			if !fixture.storedReport(t).knowsTheContents() {
				t.Error("the catalog no longer says this backup's contents were read")
			}
			if got := fixture.catalogRow(t, sealedBackupID).Verified; got != verifiedOK {
				t.Errorf("catalog says %q, want %q", got, verifiedOK)
			}
		})
	}
}

func TestAKeptReadSurvivesEveryLaterKeylessScrub(t *testing.T) {
	fixture := newSealedFixture(t)
	fixture.readWithItsOwnKey(t)
	first := infoOf(fixture.scrub(t), checkArchiveReadEarlier)

	second := fixture.scrub(t)

	if got := infoOf(second, checkArchiveReadEarlier); got == "" || got != first {
		t.Fatalf("the second keyless scrub kept %q, want what the first kept: %q", got, first)
	}
	if !fixture.storedReport(t).knowsTheContents() {
		t.Error("the catalog no longer says this backup's contents were read")
	}
}

func TestAKeylessScrubInventsNoEarlierRead(t *testing.T) {
	fixture := newSealedFixture(t)
	fixture.scrub(t)

	report := fixture.scrub(t)

	if got := outcomeOf(report, checkArchiveReadEarlier); got != "" {
		t.Errorf("%s = %q on a backup nothing ever read", checkArchiveReadEarlier, got)
	}
	if report.knowsTheContents() || fixture.storedReport(t).knowsTheContents() {
		t.Error("a backup nothing ever read is recorded as read")
	}
}

func TestAnEarlierReadIsKeptOnlyForTheBytesThatWereRead(t *testing.T) {
	const otherBytesRead = "0123456789abcdef…"
	notKept := []struct {
		name   string
		since  func(t *testing.T, f *sealedFixture)
		passes bool
	}{
		{"the stored archive changed since", func(t *testing.T, f *sealedFixture) {
			damaged := append([]byte(nil), f.ciphertext...)
			damaged[len(damaged)-1] ^= 0xff
			if _, err := f.engine.Storage.Put(context.Background(), sealedStorageKey, strings.NewReader(string(damaged))); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"the read was of bytes with another hash", func(t *testing.T, f *sealedFixture) {
			f.revise(t, func(row *store.Backup) {
				report := f.storedReport(t)
				for i := range report.Checks {
					if report.Checks[i].Name == checkCiphertextSHA {
						report.Checks[i].Info = otherBytesRead
					}
				}
				row.VerificationJSON = mustJSON(report)
			})
		}, true},
		{"the read ended in a failed verification", func(t *testing.T, f *sealedFixture) {
			f.revise(t, func(row *store.Backup) {
				report := f.storedReport(t)
				report.add("db:app", false, "unexpected dump header")
				row.Verified, row.VerificationJSON = verifiedFailed, mustJSON(report)
			})
		}, true},
		{"the archive's hash was never recorded to compare", func(t *testing.T, f *sealedFixture) {
			f.revise(t, func(row *store.Backup) { row.CipherSHA256 = "" })
		}, true},
	}
	for _, situation := range notKept {
		t.Run(situation.name, func(t *testing.T) {
			fixture := newSealedFixture(t)
			fixture.readWithItsOwnKey(t)
			situation.since(t, fixture)

			report := fixture.scrub(t)

			if report.OK != situation.passes {
				t.Fatalf("scrub passed = %v, want %v: %s", report.OK, situation.passes, report.Summary())
			}
			if got := outcomeOf(report, checkArchiveReadEarlier); got != "" {
				t.Errorf("%s = %q, want the earlier read not kept", checkArchiveReadEarlier, got)
			}
			if fixture.storedReport(t).knowsTheContents() {
				t.Error("the catalog still says the contents were read")
			}
		})
	}
}

// A copy on a destination is scrubbed on its own, and its result is stamped on
// that copy. It says nothing about the local archive that was read.
func TestAKeptReadIsOfTheLocalArchiveOnly(t *testing.T) {
	const bytesRead = "0011223344556677…"
	sameBytes := Check{Name: checkCiphertextSHA, OK: true, Info: bytesRead}
	read := &VerificationReport{OK: true, At: nowRFC3339(), Checks: []Check{sameBytes, {Name: checkArchiveComplete, OK: true}}}
	unopened := &VerificationReport{OK: true, Checks: []Check{sameBytes, {Name: checkArchivePayload, OK: true}}}
	row := &store.Backup{CipherSHA256: "recorded", Verified: verifiedOK, VerificationJSON: mustJSON(read)}

	if _, kept := earlierReadToKeep(row, "a-destination", unopened); kept {
		t.Error("a destination copy's scrub kept a read of the local archive")
	}
	if _, kept := earlierReadToKeep(row, sourceLocal, unopened); !kept {
		t.Error("the local archive's scrub did not keep its own earlier read")
	}
}
