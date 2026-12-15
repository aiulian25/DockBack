package backup

import (
	"slices"

	"dockback/internal/store"
)

// What a send did, destination by destination (DBC-008). MirrorExisting saves each
// copy's state on the backup, and used to answer nil whatever that state was: a
// copy deferred for its window, left without its envelope or never started read
// the same to a caller as one that arrived. A caller that counts could only count
// wrong. The answer per destination is read off the copy the send recorded, so it
// cannot disagree with what the backup itself shows.

// SendOutcome is where a send left one destination's copy.
type SendOutcome string

const (
	// SendPublished is a finished copy this send put there: the archive, and its
	// recovery envelope proven beside it.
	SendPublished SendOutcome = "published"
	// SendAlreadyHealthy is a sound copy that was there before. Nothing was sent.
	SendAlreadyHealthy SendOutcome = "already-healthy"
	// SendDeferred is a copy put off that goes without anyone asking: when its
	// upload window opens, or when the generation under it has arrived.
	SendDeferred SendOutcome = "deferred"
	// SendFailed is a copy that is not finished and is not simply waiting: the
	// upload or the envelope failed, the send was stopped part-way, or the copy was
	// incomplete before and this send did not finish it.
	SendFailed SendOutcome = "failed"
	// SendRefused is a destination left without a sound copy that no retry will
	// give one: someone has to act first, and Detail says on what.
	SendRefused SendOutcome = "refused"
)

const (
	reasonDestinationDisabled = "this destination is disabled"
	reasonDestinationUnknown  = "this destination no longer exists"
	reasonSendStopped         = "the send was stopped before this copy was finished"
)

// SendResult is what a send did for one destination it was asked about.
type SendResult struct {
	DestID  string
	Name    string
	Outcome SendOutcome
	// Detail is why, in the words the copy itself carries. Empty for a copy that
	// is sound.
	Detail string
}

// sendPlan splits the destinations a send was asked about into the ones it still
// has something to send to, and the answer for each one it does not.
type sendPlan struct {
	selected []string
	settled  []SendResult
	names    map[string]string
}

// planSend decides that split. asked is the destinations named, or none for every
// enabled one. healthy is the destinations that already hold a sound copy. Pure.
func planSend(destinations []*store.Destination, asked []string, healthy map[string]bool) sendPlan {
	plan := sendPlan{names: map[string]string{}}
	everyEnabled := len(asked) == 0
	for _, d := range destinations {
		plan.names[d.ID] = d.Name
		partOfSend := slices.Contains(asked, d.ID) || (everyEnabled && d.Enabled)
		if !partOfSend {
			continue
		}
		switch {
		case !d.Enabled:
			plan.settled = append(plan.settled, SendResult{DestID: d.ID, Name: d.Name, Outcome: SendRefused, Detail: reasonDestinationDisabled})
		case healthy[d.ID]:
			plan.settled = append(plan.settled, SendResult{DestID: d.ID, Name: d.Name, Outcome: SendAlreadyHealthy})
		default:
			plan.selected = append(plan.selected, d.ID)
		}
	}
	for _, destID := range asked {
		if _, known := plan.names[destID]; !known {
			plan.settled = append(plan.settled, SendResult{DestID: destID, Name: destID, Outcome: SendRefused, Detail: reasonDestinationUnknown})
		}
	}
	return plan
}

// refusing answers for the selected destinations a send turned out unable to send
// to, with why. sentTo is the ones it can.
func (p sendPlan) refusing(sentTo []string, why string) []SendResult {
	var refused []SendResult
	for _, destID := range p.selected {
		if slices.Contains(sentTo, destID) {
			continue
		}
		refused = append(refused, SendResult{DestID: destID, Name: p.names[destID], Outcome: SendRefused, Detail: why})
	}
	return refused
}

// sent answers for each destination the send set out to send to, from the copy it
// recorded there. One it recorded nothing for was stopped before it got that far.
func (p sendPlan) sent(sentTo []string, recorded []Location) []SendResult {
	results := make([]SendResult, 0, len(sentTo))
	for _, destID := range sentTo {
		index, wasRecorded := copyIndex(recorded, destID)
		if !wasRecorded {
			results = append(results, SendResult{DestID: destID, Name: p.names[destID], Outcome: SendFailed, Detail: reasonSendStopped})
			continue
		}
		l := recorded[index]
		results = append(results, SendResult{DestID: destID, Name: l.Name, Outcome: outcomeOfCopy(l), Detail: l.Detail})
	}
	return results
}

// outcomeOfCopy reads a send's outcome off the copy it recorded. A copy the drain
// has given up on, one held back by a generation only a person can put right, and
// one that failed its check and was not replaced all stay as they are until someone
// acts. A copy still waiting for a generation on its way goes by itself. Pure.
func outcomeOfCopy(l Location) SendOutcome {
	heldBack := parentDependency{state: l.Blocked}
	switch {
	case l.Healthy():
		return SendPublished
	case l.GaveUp, heldBack.needsSomeone(), l.awaitsReplacing():
		return SendRefused
	case l.Status == "deferred", heldBack.holdsBack():
		return SendDeferred
	}
	return SendFailed
}
