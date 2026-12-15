package backup

import (
	"fmt"

	"dockback/internal/store"
)

// A write-only backup's contents are read only while a restore holds its offline
// key. Every other verification of it weighs the stored bytes and no more, and a
// scrub saves its report over the one before. So the one report that said the
// contents were read lasted until the next scrub, and the backup then counted as
// never read: retention went back to keeping an older backup on its account.
//
// What a read found is about the bytes it read. While the stored archive still
// hashes to the same value, it still stands, and a verification that could not
// open the archive keeps it, as a check of its own that says when the read was.
// It keeps nothing of a read that failed, of bytes with another hash, or of a
// hash that was never recorded to compare with.

const earlierReadInfo = "read through with the offline key at %s; the stored bytes are unchanged since"

// earlierReadToKeep returns the check a verification of the local archive should
// keep from the one on record, when this one could not open the archive and that
// one read it, or itself kept such a read.
func earlierReadToKeep(onRecord *store.Backup, source string, report *VerificationReport) (Check, bool) {
	nothingKept := Check{}
	if !weighedTheLocalArchiveUnopened(source, report) {
		return nothingKept, false
	}
	recordedAsVerified := onRecord.CipherSHA256 != "" && onRecord.Verified == verifiedOK
	if !recordedAsVerified {
		return nothingKept, false
	}
	earlier := &VerificationReport{}
	if unmarshal(onRecord.VerificationJSON, earlier) != nil || !earlier.OK {
		return nothingKept, false
	}
	if !ofTheSameBytes(earlier, report) {
		return nothingKept, false
	}
	if kept, found := earlier.passing(checkArchiveReadEarlier); found {
		return kept, true
	}
	if !earlier.readTheContents() {
		return nothingKept, false
	}
	return Check{Name: checkArchiveReadEarlier, OK: true, Info: fmt.Sprintf(earlierReadInfo, earlier.At)}, true
}

// weighedTheLocalArchiveUnopened says a report is of the local archive, passed,
// and is of a write-only backup whose contents it could not read.
func weighedTheLocalArchiveUnopened(source string, report *VerificationReport) bool {
	return isLocalSource(source) && report.OK && report.passed(checkArchivePayload)
}

// ofTheSameBytes says two reports hashed the stored archive to the same value.
func ofTheSameBytes(earlier, report *VerificationReport) bool {
	then, hashedThen := earlier.passing(checkCiphertextSHA)
	now, hashedNow := report.passing(checkCiphertextSHA)
	return hashedThen && hashedNow && then.Info != "" && then.Info == now.Info
}

// keepEarlierRead adds to a scrub's report what an earlier read of the same bytes
// found. The row is read afresh: the scrub may have run for an hour, and the read
// worth keeping may have been saved meanwhile.
func (e *Engine) keepEarlierRead(id, source string, report *VerificationReport) {
	if !weighedTheLocalArchiveUnopened(source, report) {
		return
	}
	onRecord, err := e.Store.GetBackup(id)
	if err != nil {
		return
	}
	kept, found := earlierReadToKeep(onRecord, source, report)
	if !found {
		return
	}
	report.Checks = append(report.Checks, kept)
}
