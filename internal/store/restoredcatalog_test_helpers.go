//go:build testhooks

// Built only under the `testhooks` tag: tests in three packages need a catalog
// that an application restore has just put in place, and Go does not share a
// package's _test.go helpers across a package boundary.

package store

import "path/filepath"

// TestOnlyRestoredCatalog makes a catalog in dataDir, lets seed fill it, takes
// the snapshot an application backup takes of it, lets settled change the live
// catalog afterwards (what happened since the backup), and then applies the
// snapshot the way a start applies a staged restore. It returns the catalog
// that is live after that, opened.
func TestOnlyRestoredCatalog(dataDir string, seed, settled func(*Store) error) (*Store, error) {
	live := filepath.Join(dataDir, liveDBName)
	original, err := Open(live)
	if err != nil {
		return nil, err
	}
	if err := seed(original); err != nil {
		original.Close()
		return nil, err
	}
	if err := original.SnapshotTo(filepath.Join(dataDir, pendingDBName)); err != nil {
		original.Close()
		return nil, err
	}
	if err := settled(original); err != nil {
		original.Close()
		return nil, err
	}
	if err := original.Close(); err != nil {
		return nil, err
	}
	if err := ApplyPendingRestore(dataDir); err != nil {
		return nil, err
	}
	return Open(live)
}
