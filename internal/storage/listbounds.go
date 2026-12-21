package storage

import (
	"errors"
	"fmt"
	"io"
)

// How much a destination may make DockBack hold for one listing.
//
// A listing walks every folder under a prefix and keeps every key, and S3, SFTP,
// SMB and WebDAV did so without limit. A destination that is hostile or broken
// could answer with endless entries, endless folders, or one endless folder, and
// a read token could ask for it again and again. Each listing now stops past
// maxListedEntries entries, files and folders together. The answer the server
// sends for one folder is bounded while it is read, not after: SFTP through a
// reader capped at maxListingResponseBytes, WebDAV through a capped body, SMB in
// batches of smbListingBatch.
const (
	// maxListedEntries is far past any real backup destination: each backup is a
	// handful of objects, and app backups are pruned to a few dozen.
	maxListedEntries = 200_000
	// maxListingResponseBytes bounds what one listing may read from an SFTP
	// server, and what one WebDAV folder's answer may be.
	maxListingResponseBytes int64 = 64 << 20
	smbListingBatch               = 1000
)

// ErrListingTooLong is a listing that passed what one listing may hold.
var ErrListingTooLong = errors.New("the destination listed more than a listing may hold, so the listing was stopped")

// listingBudget counts the entries a listing has taken.
type listingBudget struct{ entries int }

// take counts one more entry, and refuses past maxListedEntries.
func (budget *listingBudget) take() error {
	budget.entries++
	if budget.entries > maxListedEntries {
		return fmt.Errorf("%w: more than %d entries", ErrListingTooLong, maxListedEntries)
	}
	return nil
}

// cappedReader reads at most left bytes, then fails with ErrListingTooLong and
// remembers that it did.
type cappedReader struct {
	reader   io.Reader
	left     int64
	exceeded bool
}

func (capped *cappedReader) Read(data []byte) (int, error) {
	if capped.left <= 0 {
		return capped.beyondTheCap()
	}
	if int64(len(data)) > capped.left {
		data = data[:capped.left]
	}
	n, err := capped.reader.Read(data)
	capped.left -= int64(n)
	return n, err
}

// beyondTheCap reads one byte past the cap: an answer that ends exactly at the
// cap ends there, and one that goes on is refused.
func (capped *cappedReader) beyondTheCap() (int, error) {
	var probe [1]byte
	n, err := capped.reader.Read(probe[:])
	if n == 0 && err != nil {
		return 0, err
	}
	capped.exceeded = true
	return 0, fmt.Errorf("%w: more than %d MiB", ErrListingTooLong, maxListingResponseBytes>>20)
}
