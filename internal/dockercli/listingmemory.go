package dockercli

import (
	"context"
	"math"
	"runtime/debug"
)

// How much memory a file listing may cost, and how many are held at once.
//
// A workload decides how many files its volumes hold. A listing of them was read
// whole, up to 512 MiB, then split, turned into a map, into an index, into JSON
// and compressed, each step holding its own copy. Measured, one million files
// peaked near 700 MiB; at the old cap the peak was several times the 1 GiB the
// shipped container may use, so a workload could have the kernel kill DockBack
// on every scheduled backup.
//
// The caps now follow DockBack's own memory limit (the heap target TuneRuntime
// sets from the cgroup), so raising DOCKBACK_MEM_LIMIT raises them. A volume
// past them is not indexed: its incremental backup takes a full copy instead,
// and browsing it streams the archive. No backup fails for it.
const (
	// assumedMemoryLimit is used when no limit can be read: the shipped mem_limit.
	assumedMemoryLimit int64 = 1 << 30
	// listingShareDivisor gives each listing a fifth of the heap target, so the
	// concurrentListings that can be held at once leave two fifths for the rest.
	listingShareDivisor = 5
	concurrentListings  = 3
	// Peak heap per byte of a listing and per file while an index is built from
	// it: measured 6.9 to 8.3 and 695 to 841 with ~100-byte paths, 10.8 to 11.9
	// and 448 to 495 with ~40-byte ones, rounded up. At the caps for the shipped
	// 1 GiB, a build peaked at 96 MiB and a load at 68 MiB of a 174 MiB share.
	listingPeakPerByte  = 12
	listingPeakPerEntry = 900
	// Peak heap per byte of a stored index's JSON while it is loaded: measured
	// 3.8 to 4.3 with long paths and 8.1 to 9.2 with short ones, rounded up.
	storedIndexPeakPerByte = 10
)

// listingSlots holds one token per listing in memory. More concurrent backups
// than concurrentListings wait for a slot rather than add another listing.
var listingSlots = make(chan struct{}, concurrentListings)

// HoldListingSlot waits for a slot to hold a file listing in memory, and returns
// the function that gives it back.
func HoldListingSlot(ctx context.Context) (release func(), err error) {
	select {
	case listingSlots <- struct{}{}:
		return func() { <-listingSlots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// listingMemoryShare is the heap one listing may use.
func listingMemoryShare() int64 {
	limit := debug.SetMemoryLimit(-1)
	if limit <= 0 || limit == math.MaxInt64 {
		limit = assumedMemoryLimit
	}
	return limit / listingShareDivisor
}

// MaxListingBytes caps what a sidecar listing may return.
func MaxListingBytes() int64 { return listingMemoryShare() / listingPeakPerByte }

// MaxListingEntries caps how many files one index may hold.
func MaxListingEntries() int { return int(listingMemoryShare() / listingPeakPerEntry) }

// MaxStoredIndexBytes caps the decompressed JSON of a stored index that is loaded.
func MaxStoredIndexBytes() int64 { return listingMemoryShare() / storedIndexPeakPerByte }
