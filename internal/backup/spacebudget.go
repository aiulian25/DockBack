package backup

import (
	"fmt"
)

// Free-space budgeting for a capture (CAP-J).
//
// A capture needs room twice: the selection is spooled raw into the work
// folder, and the compressed archive is then written to the backup target while
// that spool is still there. Each used to be checked against free space on its
// own. The default work folder is a folder inside the backup target, so both
// come out of one figure, and a capture that passed each check could need nearly
// twice what was free. A stack snapshot prepares every member before it copies
// any of them, so one member's check could not see the room the others would
// take either.

const (
	// spoolHeadroomDivisor adds one fifth to the selection for the spool: tar
	// framing and whatever the mounts grow by while they are read.
	spoolHeadroomDivisor = 5
	// targetFillPercent is how much of the target's free space an archive on a
	// disk of its own may be estimated to take.
	targetFillPercent = 95
)

// spaceReading is free capacity where it could be read. A read that failed is
// not known, and nothing is concluded from it; a read that succeeded and found
// nothing free is zero, and is.
type spaceReading struct {
	free  uint64
	known bool
}

func measuredSpace(free uint64) spaceReading { return spaceReading{free: free, known: true} }

// spaceClaims is the room already promised to the members of one stack snapshot
// that were prepared before this one. None of it has been written yet, so no
// free-space reading shows it.
type spaceClaims struct {
	spool   uint64
	archive uint64
}

// spacePlan is one capture's room, as far as it can be known before copying.
type spacePlan struct {
	selection int64 // uncompressed bytes selected
	archive   int64 // estimated compressed archive, a prediction and not a bound
	claimed   spaceClaims
	work      spaceReading
	target    spaceReading
	// shared is true when the work folder and the backup target are known to be
	// one filesystem, so both allocations come out of one free figure.
	shared  bool
	workDir string
}

func spoolNeed(selection int64) uint64 {
	if selection <= 0 {
		return 0
	}
	return uint64(selection) + uint64(selection)/spoolHeadroomDivisor
}

func (plan spacePlan) spool() uint64    { return spoolNeed(plan.selection) }
func (plan spacePlan) stored() uint64   { return uint64(max(plan.archive, 0)) }
func (plan spacePlan) spools() uint64   { return plan.claimed.spool + plan.spool() }
func (plan spacePlan) archives() uint64 { return plan.claimed.archive + plan.stored() }

// refusal is why the capture should not start, nil when nothing measured rules
// it out. A nil is not a promise that it fits: the archive size is an estimate,
// and a reading that could not be taken is not held against the capture. Pure.
func (plan spacePlan) refusal() error {
	if plan.shared {
		return plan.sharedDiskRefusal()
	}
	if plan.work.known && plan.spools() > plan.work.free {
		return fmt.Errorf("not enough scratch space to spool the backup in %s: need ~%s%s, only %s free — set DOCKBACK_WORK_DIR to a larger disk or deselect large paths",
			plan.workDir, humanBytes(int64(plan.spools())), plan.claimedNote(plan.claimed.spool), humanBytes(int64(plan.work.free)))
	}
	if plan.target.known && plan.archives() > plan.target.free/100*targetFillPercent {
		return fmt.Errorf("estimated compressed backup ~%s%s won't fit in %s free at the backup target (from ~%s of volume data) — free space or deselect large paths",
			humanBytes(int64(plan.archives())), plan.claimedNote(plan.claimed.archive), humanBytes(int64(plan.target.free)), humanBytes(plan.selection))
	}
	return nil
}

// sharedDiskRefusal judges the spool and the archive together against the one
// free figure they share.
func (plan spacePlan) sharedDiskRefusal() error {
	free, known := plan.sharedFree()
	if !known {
		return nil
	}
	together := plan.spools() + plan.archives()
	if together <= free {
		return nil
	}
	return fmt.Errorf("not enough space on the disk that holds both the work folder %s and the backups: this backup needs ~%s there while it is written (~%s to spool the data and an estimated ~%s for the archive beside it%s), only %s free — set DOCKBACK_WORK_DIR to another disk, free space, or deselect large paths",
		plan.workDir, humanBytes(int64(together)), humanBytes(int64(plan.spools())), humanBytes(int64(plan.archives())),
		plan.claimedNote(plan.claimed.spool+plan.claimed.archive), humanBytes(int64(free)))
}

// sharedFree is the free space of the one disk, from whichever reading was
// taken; they describe the same filesystem.
func (plan spacePlan) sharedFree() (uint64, bool) {
	if plan.work.known {
		return plan.work.free, true
	}
	return plan.target.free, plan.target.known
}

func (plan spacePlan) claimedNote(claimed uint64) string {
	if claimed == 0 {
		return ""
	}
	return fmt.Sprintf(", %s of it for the other services of this snapshot", humanBytes(int64(claimed)))
}

// claim adds this capture's room to what the rest of its snapshot must leave free.
func (claims *spaceClaims) claim(plan spacePlan) {
	if claims == nil {
		return
	}
	claims.spool += plan.spool()
	claims.archive += plan.stored()
}
