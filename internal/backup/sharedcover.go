package backup

import (
	"fmt"
	"time"
)

// Whether a shared folder is covered by another container's backups (CAP-L).
//
// A container that skips a folder it shares with another one records the other
// as the folder's owner (F83), and the skip then stops counting as missing data.
// That record is written once, at capture, and used to be taken at its word
// everywhere afterwards: a "success" row was enough, whether or not the owner's
// backup had passed verification, and whether or not it still existed. Coverage
// is now judged from the owner's backups as they stand, by the evidence the
// retention review already requires before it lets go of anything: a backup
// that is verified and whose chain restores.

// CoverStanding is what a skipped shared folder can rely on in its owner's backups.
type CoverStanding int

const (
	// CoverUsable: a verified backup of the owner whose chain restores holds the folder.
	CoverUsable CoverStanding = iota
	// CoverFailed: the owner's backups that hold the folder failed verification,
	// or stand on a chain that does not restore.
	CoverFailed
	// CoverPending: the owner's backups that hold the folder have not been verified yet.
	CoverPending
	// CoverGone: no backup of the owner holds the folder any more. They were
	// pruned or deleted, or the owner stopped capturing it.
	CoverGone
	// CoverUnreadable: the owner's records could not be read, so nothing is known.
	CoverUnreadable
)

// Lapse says, for an operator, why a recorded owner no longer covers the folder.
// Empty for cover that is usable.
func (standing CoverStanding) Lapse(owner string) string {
	switch standing {
	case CoverFailed:
		return fmt.Sprintf("it was recorded as captured by %s, but %s's backups that hold it did not pass verification", owner, owner)
	case CoverPending:
		return fmt.Sprintf("it was recorded as captured by %s, but %s's backups that hold it have not been verified yet", owner, owner)
	case CoverGone:
		return fmt.Sprintf("it was recorded as captured by %s, but no backup of %s holds it any more", owner, owner)
	case CoverUnreadable:
		return fmt.Sprintf("it was recorded as captured by %s, but %s's backup records could not be read", owner, owner)
	default:
		return ""
	}
}

// sharedFolderHolding is one backup of an owner that holds a shared folder.
type sharedFolderHolding struct {
	proven    bool
	recorded  string // the catalog's verification state for the backup
	createdAt int64
}

// ownerHoldings is what an owner's backups hold: host folder → the backups
// holding it. readable is false when the owner's records could not be read.
type ownerHoldings struct {
	bySource map[string][]sharedFolderHolding
	readable bool
}

func (e *Engine) holdingsOfOwner(nodeID, owner string) ownerHoldings {
	evidence, err := e.recoveryEvidence(nodeID, owner)
	if err != nil {
		return ownerHoldings{}
	}
	strengths := provenStrengths(evidence)
	holdings := ownerHoldings{bySource: map[string][]sharedFolderHolding{}, readable: true}
	for _, item := range evidence {
		holding := sharedFolderHolding{proven: strengths[item.id] != unproven, recorded: item.recorded, createdAt: item.createdAt}
		for _, volume := range item.manifest.Volumes {
			if volume.Type == mountTypeBind && volume.Source != "" {
				holdings.bySource[volume.Source] = append(holdings.bySource[volume.Source], holding)
			}
		}
	}
	return holdings
}

// standingOf judges one folder from the backups that hold it, counting only
// those made at or after since. Pure.
func (holdings ownerHoldings) standingOf(source string, since int64) CoverStanding {
	if !holdings.readable {
		return CoverUnreadable
	}
	held, failed := false, false
	for _, holding := range holdings.bySource[source] {
		if holding.createdAt < since {
			continue
		}
		if holding.proven {
			return CoverUsable
		}
		held = true
		// A backup that is verified and still unproven stands on a chain that
		// does not restore: that is a failure of the evidence, not a wait.
		failed = failed || holding.recorded == verifiedFailed || holding.recorded == verifiedOK
	}
	if !held {
		return CoverGone
	}
	if failed {
		return CoverFailed
	}
	return CoverPending
}

// CoverReview answers, for many skipped folders, what each can rely on now. An
// owner's backups are read once however many skips name it.
type CoverReview struct {
	engine *Engine
	owners map[[2]string]ownerHoldings // [node id, owner] → what its backups hold
}

// NewCoverReview starts a review. It reads nothing until it is asked.
func (e *Engine) NewCoverReview() *CoverReview {
	return &CoverReview{engine: e, owners: map[[2]string]ownerHoldings{}}
}

func (review *CoverReview) holdings(nodeID, owner string) ownerHoldings {
	key := [2]string{nodeID, owner}
	holdings, read := review.owners[key]
	if !read {
		holdings = review.engine.holdingsOfOwner(nodeID, owner)
		review.owners[key] = holdings
	}
	return holdings
}

// Standing is what a skip recorded as covered can rely on now. A skip that names
// no owner has no cover to judge and is reported as gone.
func (review *CoverReview) Standing(nodeID string, skip SkippedMount) CoverStanding {
	if skip.CoveredBy == "" || skip.Source == "" {
		return CoverGone
	}
	return review.holdings(nodeID, skip.CoveredBy).standingOf(skip.Source, 0)
}

// Settle rewrites, on this copy of a manifest, every skip whose recorded owner no
// longer gives usable cover: the owner is taken off, so the skip counts as
// missing data wherever skips are counted, and CoverLapsed says who was named
// and why. The stored manifest is not touched: what capture recorded stays as
// history.
func (review *CoverReview) Settle(nodeID string, man *Manifest) {
	if man == nil {
		return
	}
	for index := range man.SkippedMounts {
		skip := &man.SkippedMounts[index]
		if skip.CoveredBy == "" {
			continue
		}
		standing := review.Standing(nodeID, *skip)
		if standing == CoverUsable {
			continue
		}
		skip.CoverLapsed = standing.Lapse(skip.CoveredBy)
		skip.CoveredBy = ""
	}
}

// coveredSourcesWindow bounds how old another container's backup may be to count
// as covering a shared source at capture — stale coverage is no coverage.
const coveredSourcesWindow = 14 * 24 * time.Hour

// CoveredSources is the host folders that OTHER containers on the node hold in a
// recent backup that is usable evidence: source → owning container name.
// excludeName is the container asking (its own backups can't cover it).
//
// The owners are found by a query bounded by time, not by a number of rows, so a
// busy node's owner is not missed for being further back than a scan reaches.
// When several containers all hold the same source, the lexicographically-first
// name wins — deterministic, so the annotation never flaps between runs.
func (e *Engine) CoveredSources(nodeID, excludeName string) map[string]string {
	since := time.Now().Add(-coveredSourcesWindow).Unix()
	owners, err := e.Store.TargetsBackedUpSince(nodeID, since)
	if err != nil {
		return nil
	}
	covered := map[string]string{}
	for _, owner := range owners {
		if owner == excludeName {
			continue
		}
		holdings := e.holdingsOfOwner(nodeID, owner)
		for source := range holdings.bySource {
			if holdings.standingOf(source, since) != CoverUsable {
				continue
			}
			if current, taken := covered[source]; !taken || owner < current {
				covered[source] = owner
			}
		}
	}
	return covered
}
