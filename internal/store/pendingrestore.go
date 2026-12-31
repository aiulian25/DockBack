package store

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Replacing the live catalog with a restored one (FIX-020).
//
// A staged restore used to be checked for being a SQLite file with four tables
// and then renamed over the live database, with the live WAL deleted first. A
// database that passed that check and could not be opened by this version left
// DockBack unable to start, with the working catalog already gone.
//
// Now a restored catalog is only put in place once it is known to open: the
// real open, with its schema and migrations, and the reads startup depends on,
// run first on a throwaway copy. The live database is then set aside, not
// deleted, and stays there until the replacement has opened where it stands. If
// anything fails, the previous database goes back, and the rejected file is
// kept under another name so the same restore is not tried on every start.

const (
	liveDBName    = "dockback.db"
	pendingDBName = "restore.db"
	// rejectedSuffix marks a staged restore that was refused. It is kept for the
	// operator to look at and never read again.
	rejectedSuffix = ".bad"
	// rollbackSuffix marks the live database while a restore is being applied.
	rollbackSuffix    = ".before-restore"
	compatProbePrefix = "compat-*.db"
)

// One restore is staged at a time (FIX-064). Every request builds its database
// in a private file and then claims the single pending name, so two requests
// cannot write over each other and the one that was accepted is the one the
// next start applies.
const (
	// stagingPattern names the private file a restore is built in.
	stagingPattern = "restore-*.db.tmp"
	// legacyStagingName is the one shared file every restore used to be built in.
	legacyStagingName = "restore.db.tmp"
)

// ErrRestoreAlreadyStaged is the refusal to stage a second, different restore
// while one is waiting for the restart that applies it.
var ErrRestoreAlreadyStaged = errors.New("another restore is already staged and will be applied at the next restart; restart DockBack to apply it before staging a different one")

// NewRestoreStagingFile creates the private file one restore request builds its
// database in. The caller ends with DiscardRestoreStagingFile, whether or not
// the file was handed to ClaimPendingRestore.
func NewRestoreStagingFile(dataDir string) (*os.File, error) {
	return os.CreateTemp(dataDir, stagingPattern)
}

// DiscardRestoreStagingFile removes a staging file and anything SQLite left
// beside it when it was checked. Safe to call after the file was claimed.
func DiscardRestoreStagingFile(staged string) {
	removeDatabaseFiles(staged)
}

// ClaimPendingRestore makes the database built at staged the restore the next
// start applies, and removes staged. The claim is one step: a pending restore
// that is already there is never replaced. If it holds the same database, this
// is the same request again and it succeeds; if it holds another, the answer is
// ErrRestoreAlreadyStaged and the pending restore is left exactly as it was.
func ClaimPendingRestore(dataDir, staged string) error {
	defer DiscardRestoreStagingFile(staged)
	pending := filepath.Join(dataDir, pendingDBName)
	err := os.Link(staged, pending)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("staging the restore: %w", err)
	}
	same, err := sameFileContent(staged, pending)
	if err != nil {
		return fmt.Errorf("comparing with the restore already staged: %w", err)
	}
	if same {
		return nil
	}
	return ErrRestoreAlreadyStaged
}

func sameFileContent(first, second string) (bool, error) {
	firstDigest, err := fileDigest(first)
	if err != nil {
		return false, err
	}
	secondDigest, err := fileDigest(second)
	if err != nil {
		return false, err
	}
	return firstDigest == secondDigest, nil
}

func fileDigest(path string) ([sha256.Size]byte, error) {
	var digest [sha256.Size]byte
	file, err := os.Open(path)
	if err != nil {
		return digest, err
	}
	defer file.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return digest, err
	}
	copy(digest[:], hasher.Sum(nil))
	return digest, nil
}

// clearAbandonedStaging removes the files of restore requests that never got as
// far as claiming the pending name: the process stopped while they were being
// built. Nothing reads them, and the pending restore is a different file.
func clearAbandonedStaging(dataDir string) {
	abandoned, _ := filepath.Glob(filepath.Join(dataDir, stagingPattern))
	for _, path := range append(abandoned, filepath.Join(dataDir, legacyStagingName)) {
		removeDatabaseFiles(path)
	}
}

// sqliteFileSuffixes are a SQLite database's files: the database, then its
// write-ahead log and shared-memory index. A log holds committed transactions
// that are not in the database file yet, so the three move together.
var sqliteFileSuffixes = []string{"", "-wal", "-shm"}

// CheckCompatible reports whether this version can run on the catalog at path:
// it opens a throwaway copy the way startup does and makes the reads startup
// depends on. The file at path is never opened for writing or changed, and no
// background work is started.
func CheckCompatible(path string) error {
	probe, err := os.CreateTemp(filepath.Dir(path), compatProbePrefix)
	if err != nil {
		return err
	}
	probePath := probe.Name()
	defer removeDatabaseFiles(probePath)
	source, err := os.Open(path)
	if err != nil {
		probe.Close()
		return err
	}
	_, copyErr := io.Copy(probe, source)
	source.Close()
	if closeErr := probe.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		return copyErr
	}
	return openAndRead(probePath)
}

// openAndRead opens a catalog as startup does, which applies the schema and its
// migrations, and makes the reads the app cannot start without.
func openAndRead(path string) error {
	st, err := Open(path)
	if err != nil {
		return err
	}
	defer st.Close()
	return st.startupReads()
}

// startupReads reads each table startup and the first page load depend on.
func (s *Store) startupReads() error {
	if _, err := s.UserCount(); err != nil {
		return fmt.Errorf("reading the account: %w", err)
	}
	if _, err := s.ListNodes(); err != nil {
		return fmt.Errorf("reading the nodes: %w", err)
	}
	if _, err := s.ListBackupSummaries("", 1); err != nil {
		return fmt.Errorf("reading the backup catalog: %w", err)
	}
	if _, err := s.ListDestinations(); err != nil {
		return fmt.Errorf("reading the destinations: %w", err)
	}
	if _, err := s.GetSetting("retention.generations", ""); err != nil {
		return fmt.Errorf("reading the settings: %w", err)
	}
	return nil
}

// ApplyPendingRestore swaps in a staged restore database (written as
// <dataDir>/restore.db by the restore handler) on startup, BEFORE the store is
// opened — the only safe moment to replace the live DB file. It first finishes
// or undoes a swap an earlier start was interrupted in. A staged file that this
// version cannot run on is set aside (.bad) rather than applied, and the
// database that was live stays live, so a bad restore never prevents the app
// from starting.
func ApplyPendingRestore(dataDir string) error {
	clearAbandonedStaging(dataDir)
	live := filepath.Join(dataDir, liveDBName)
	if err := settleInterruptedRestore(live); err != nil {
		return err
	}
	pending := filepath.Join(dataDir, pendingDBName)
	if _, err := os.Stat(pending); err != nil {
		return nil // nothing staged
	}
	if err := validateStaged(pending); err != nil {
		return errors.Join(fmt.Errorf("staged restore rejected, the current database is unchanged: %w", err), reject(pending, pending))
	}
	if err := markOperationsImported(pending); err != nil {
		return errors.Join(fmt.Errorf("staged restore rejected, the current database is unchanged: its queue and hold records could not be marked for review: %w", err), reject(pending, pending))
	}
	if err := setAside(live); err != nil {
		return errors.Join(fmt.Errorf("apply restore: the current database could not be set aside, so nothing was replaced: %w", err), putBack(live))
	}
	if err := os.Rename(pending, live); err != nil {
		return errors.Join(fmt.Errorf("apply restore: %w", err), putBack(live))
	}
	return confirmReplacement(live, pending)
}

// validateStaged checks a staged restore before anything is moved.
func validateStaged(pending string) error {
	if err := ValidateDBFile(pending); err != nil {
		return err
	}
	if err := CheckCompatible(pending); err != nil {
		return fmt.Errorf("this version of DockBack cannot run on it: %w", err)
	}
	return nil
}

// confirmReplacement opens the database that has just been put in place. Only
// then is the previous one let go. One that does not open is taken out again,
// kept as a rejected file beside pending's name, and the previous one put back.
func confirmReplacement(live, pending string) error {
	if err := openAndRead(live); err != nil {
		return errors.Join(fmt.Errorf("the restored database did not open, so the previous one was put back: %w", err), reject(live, pending), putBack(live))
	}
	return discardRollback(live)
}

// settleInterruptedRestore deals with what a start that died part-way through
// a restore left behind. A replacement that is in place beside the database it
// replaced has not been confirmed: it is confirmed now, or taken out. Otherwise
// whatever was set aside goes back where it was.
func settleInterruptedRestore(live string) error {
	if !exists(live + rollbackSuffix) {
		return putBack(live)
	}
	if !exists(live) {
		return putBack(live)
	}
	return confirmReplacement(live, filepath.Join(filepath.Dir(live), pendingDBName))
}

// setAside moves the live database's files out of the way, side files first, so
// a crash part-way leaves the database file where the next start looks for it.
func setAside(live string) error {
	for index := len(sqliteFileSuffixes) - 1; index >= 0; index-- {
		suffix := sqliteFileSuffixes[index]
		if !exists(live + suffix) {
			continue
		}
		if err := os.Rename(live+suffix, live+rollbackSuffix+suffix); err != nil {
			return err
		}
	}
	return nil
}

// putBack returns every file that was set aside and whose place is free.
func putBack(live string) error {
	var failures []error
	for _, suffix := range sqliteFileSuffixes {
		aside := live + rollbackSuffix + suffix
		if !exists(aside) || exists(live+suffix) {
			continue
		}
		if err := os.Rename(aside, live+suffix); err != nil {
			failures = append(failures, fmt.Errorf("putting the previous database back: %w", err))
		}
	}
	return errors.Join(failures...)
}

// discardRollback removes the database that was set aside, once the one that
// replaced it has opened.
func discardRollback(live string) error {
	var failures []error
	for _, suffix := range sqliteFileSuffixes {
		if err := os.Remove(live + rollbackSuffix + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// reject keeps a refused database under the rejected name of the staged restore
// it came from, replacing an older rejected file, and removes its side files.
func reject(database, pending string) error {
	rejected := pending + rejectedSuffix
	if err := os.Rename(database, rejected); err != nil {
		return fmt.Errorf("the rejected restore could not be set aside as %s: %w", filepath.Base(rejected), err)
	}
	for _, suffix := range sqliteFileSuffixes[1:] {
		_ = os.Remove(database + suffix)
	}
	return nil
}

func removeDatabaseFiles(path string) {
	for _, suffix := range sqliteFileSuffixes {
		_ = os.Remove(path + suffix)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
