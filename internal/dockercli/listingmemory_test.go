package dockercli

import (
	"context"
	"runtime/debug"
	"testing"
	"time"
)

// The caps follow DockBack's memory limit, so raising DOCKBACK_MEM_LIMIT raises
// them, and at the shipped limit the listings that can be held at once fit in
// it with room to spare.
func TestListingCapsFollowTheMemoryLimit(t *testing.T) {
	previous := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(previous) })

	const shipped = 1 << 30
	debug.SetMemoryLimit(shipped * 85 / 100)
	atShipped := MaxListingEntries()
	worstCase := int64(concurrentListings) * max(MaxListingBytes()*listingPeakPerByte, int64(atShipped)*listingPeakPerEntry)
	if worstCase > shipped*85/100*3/5 {
		t.Errorf("three listings at their caps can use %d MiB of a %d MiB heap target", worstCase>>20, shipped*85/100>>20)
	}
	if MaxListingBytes() >= 512<<20 || atShipped < 100_000 {
		t.Errorf("at the shipped limit: %d MiB of listing and %d files", MaxListingBytes()>>20, atShipped)
	}

	debug.SetMemoryLimit(4 * shipped * 85 / 100)
	if got := MaxListingEntries(); got < 3*atShipped {
		t.Errorf("four times the memory allows %d files, %d at the shipped limit", got, atShipped)
	}
}

// More listings than the slots wait, and a cancelled wait gives up.
func TestListingSlotsHoldAtMostThree(t *testing.T) {
	var releases []func()
	for range concurrentListings {
		release, err := HoldListingSlot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := HoldListingSlot(ctx); err == nil {
		t.Fatal("a fourth listing was let in")
	}
	releases[0]()
	release, err := HoldListingSlot(context.Background())
	if err != nil {
		t.Fatalf("a freed slot was not given out: %v", err)
	}
	release()
	for _, release := range releases[1:] {
		release()
	}
}
