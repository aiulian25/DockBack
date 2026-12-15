package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"dockback/internal/notify"
	"dockback/internal/store"
)

// The offsite drain. A copy that is deferred, failed or incomplete is sent later,
// without a new backup and without anyone asking. The copy's own Location is the
// queue entry: it is already durable, already one per backup and destination, and
// cannot disagree with what the UI shows. A restart loses nothing, because a copy
// only stops being pending once its publication is recorded.

const (
	// offsiteRetryBase is the wait after a copy's first failure, doubled each time.
	offsiteRetryBase = 15 * time.Minute
	// offsiteRetryMax is the longest wait: a destination that comes back after a long
	// outage is still found, within a day, at a cost of one try a day per copy.
	offsiteRetryMax = 24 * time.Hour
	// offsiteAlertAfterAttempts is when a copy that keeps failing is worth telling
	// someone about, once.
	offsiteAlertAfterAttempts = 8
)

// ErrMirrorBusy says this backup is already being mirrored by someone else.
var ErrMirrorBusy = errors.New("this backup is already being mirrored")

// ErrNothingToMirror says every destination asked about already holds a good copy.
var ErrNothingToMirror = errors.New("all enabled destinations already have a copy of this backup")

// ErrMirrorSourceGone says the archive a mirror would read from no longer exists
// and every destination asked about needs it, so trying again cannot help. A copy
// whose archive is already on its destination is not answered this way: it is
// finished from those bytes (DBC-004).
var ErrMirrorSourceGone = errors.New("the local archive for this backup is missing — cannot mirror")

// offsiteRetryDelay is the wait after a copy's nth failed attempt. Pure.
func offsiteRetryDelay(attempts int) time.Duration {
	delay := offsiteRetryBase
	for i := 1; i < attempts && delay < offsiteRetryMax; i++ {
		delay *= 2
	}
	return min(delay, offsiteRetryMax)
}

// stampOffsiteAttempts records another failure on each copy that just failed,
// counting on from what prior says, and returns the copies that have now failed
// often enough to report. Pure.
func stampOffsiteAttempts(fresh, prior []Location, now time.Time) (alert []Location) {
	attempts := make(map[string]int, len(prior))
	for _, l := range prior {
		attempts[l.DestID] = l.Attempts
	}
	for i := range fresh {
		l := &fresh[i]
		if l.Kind != "dest" || (l.Status != "failed" && l.Status != LocationIncomplete) {
			continue
		}
		l.Attempts = attempts[l.DestID] + 1
		l.NextAttemptAt = now.Add(offsiteRetryDelay(l.Attempts)).Unix()
		if l.Attempts == offsiteAlertAfterAttempts {
			alert = append(alert, *l)
		}
	}
	return alert
}

// Where a delta's copy stands with the generations under it on one destination
// (DBC-007). A delta is useless without them, so a green copy of one is only true
// once theirs are. Waiting passes by itself. Every other state lasts until someone
// acts, and the copy says which generation and what to do.
const (
	// BlockedParentWaiting is a generation whose own copy is still on its way.
	BlockedParentWaiting = "parent-waiting"
	// BlockedParentMissing is a generation the catalog no longer has.
	BlockedParentMissing = "parent-missing"
	// BlockedParentFailed is a generation whose copy cannot be sent.
	BlockedParentFailed = "parent-failed"
	// BlockedParentDamaged is a generation whose copy failed its last check.
	BlockedParentDamaged = "parent-damaged"
	// BlockedChainLoop is a chain that leads back into itself.
	BlockedChainLoop = "chain-loop"
	// BlockedChainTooDeep is a chain longer than any chain can be.
	BlockedChainTooDeep = "chain-too-deep"
)

// maxGenerationsUnder bounds the walk down a chain: none holds more generations
// than the longest "full every" setting allows.
const maxGenerationsUnder = IncrementalFullEveryMax

const (
	// offsiteDrainPage is how many pending backups one read of the catalog brings
	// back. A sweep reads page after page until none is left, so the number bounds
	// what is held at once and how long one read keeps the catalog from everything
	// else, not how much a sweep gets through. SQLite has to read through a row's
	// manifest to reach its copies, so with manifests near 100 KB a page of 500
	// held the catalog for almost half a second; a fifth of that is the choice.
	offsiteDrainPage = 100
	// sweepGenerationsKept is how many generations one sweep remembers before it
	// starts over. Forgetting costs a read of the catalog and nothing else.
	sweepGenerationsKept = 4096
)

// chainManifestFields are the manifest keys a walk down a chain reads: enough to
// find the generation underneath, and none of what makes a manifest large.
// chainwork_test.go checks each against the Manifest type and against chainStep.
var chainManifestFields = []string{"backup_id", "parent", "incremental"}

// chainStep is what a manifest says of its backup's place in a chain: the keys
// chainManifestFields names, and all a walk reads of a manifest.
type chainStep struct {
	BackupID    string `json:"backup_id"`
	Parent      string `json:"parent"`
	Incremental bool   `json:"incremental"`
}

// chainLink is one generation as a walk down a chain reads it: the catalog's row,
// with its copies and its manifest's chain step read out once however many deltas
// above it ask. Nothing changes a link once it is made.
type chainLink struct {
	backup *store.Backup
	copies []Location
	step   chainStep
}

// linkOf reads a generation's copies and chain step. A manifest that cannot be
// read names no parent, so a walk ends at it.
func linkOf(generation *store.Backup) *chainLink {
	link := &chainLink{backup: generation, copies: storedLocations(generation.LocationsJSON)}
	_ = unmarshal(generation.ManifestJSON, &link.step)
	return link
}

// generationLookup fetches one generation of a chain by its id.
type generationLookup func(id string) (*chainLink, error)

// chainGeneration reads a generation from the catalog, every time it is asked.
func (e *Engine) chainGeneration(id string) (*chainLink, error) {
	generation, err := e.Store.GetBackupGeneration(id, chainManifestFields)
	if err != nil {
		return nil, err
	}
	return linkOf(generation), nil
}

// sweepGenerations remembers the generations one sweep of the drain has read.
// Every delta waiting on a chain asks about the generations under it, once for
// each of its copies, and the deltas above it ask about the same ones again: a
// chain of thirty waiting copies used to cost several hundred reads a minute for
// what thirty rows say (DBC-013). What is remembered is only as true as the last
// read, so the sweep forgets all of it whenever it sends something, and a send
// decides from the catalog itself, not from here.
type sweepGenerations struct {
	fetch      generationLookup
	remembered map[string]*chainLink
}

func newSweepGenerations(fetch generationLookup) *sweepGenerations {
	return &sweepGenerations{fetch: fetch, remembered: map[string]*chainLink{}}
}

// lookup answers from what the sweep has read, and reads the catalog otherwise. A
// generation that could not be read is asked for again the next time.
func (generations *sweepGenerations) lookup(id string) (*chainLink, error) {
	if generation, known := generations.remembered[id]; known {
		return generation, nil
	}
	generation, err := generations.fetch(id)
	if err != nil {
		return nil, err
	}
	generations.remember(generation)
	return generation, nil
}

func (generations *sweepGenerations) remember(generation *chainLink) {
	if len(generations.remembered) >= sweepGenerationsKept {
		generations.forgetAll()
	}
	generations.remembered[generation.backup.ID] = generation
}

func (generations *sweepGenerations) forget(id string) { delete(generations.remembered, id) }

func (generations *sweepGenerations) forgetAll() { clear(generations.remembered) }

const (
	// causeSourceFailed is why a generation whose archive failed verification is
	// never sent anywhere.
	causeSourceFailed = "its archive failed verification"
	// causeUnrecorded stands in for a copy that was given up without a reason.
	causeUnrecorded = "no reason was recorded"
)

// parentDependency is what on one destination stands between a delta and its copy.
// The zero value is nothing.
type parentDependency struct {
	state      string // a Blocked value, "" when the delta may go
	generation string // the backup that stands in the way
	cause      string // what that generation's copy says of itself
	// unsent is a wait for a generation that was never sent to this destination.
	// Sending the delta sends that generation first, so the delta goes ahead.
	unsent bool
}

func (d parentDependency) holdsBack() bool { return d.state != "" }

// needsSomeone reports whether the wait ends only when a person acts.
func (d parentDependency) needsSomeone() bool {
	return d.holdsBack() && d.state != BlockedParentWaiting
}

// detail says why the delta waits and, where waiting will not end it, what to do.
func (d parentDependency) detail() string {
	generation := short(d.generation)
	switch d.state {
	case BlockedParentMissing:
		return fmt.Sprintf("parent generation %s is no longer in the catalog, so a copy of this backup here could not be restored. Run Scan & adopt on a destination that still holds that generation, or take a new full backup", generation)
	case BlockedParentFailed:
		return fmt.Sprintf("parent generation %s cannot be sent to this destination (%s). Open that backup to see why, then use Send offsite now there, or take a new full backup", generation, firstNonEmpty(d.cause, causeUnrecorded))
	case BlockedParentDamaged:
		return fmt.Sprintf("the copy of parent generation %s on this destination failed its last check. Open that backup and verify the copy again, or use Send offsite now there to replace it", generation)
	case BlockedChainLoop:
		return fmt.Sprintf("this backup's chain leads back to generation %s, so it cannot be followed. Take a new full backup", generation)
	case BlockedChainTooDeep:
		return fmt.Sprintf("this backup's chain is longer than %d generations, which no chain can be. Take a new full backup", maxGenerationsUnder)
	}
	return fmt.Sprintf("waiting for parent generation %s to reach this destination", generation)
}

// blocksSend reports whether the delta must not be sent yet. A wait for a
// generation that was never sent does not: the send takes it there first.
func (d parentDependency) blocksSend() bool { return d.holdsBack() && !d.unsent }

// recordedOn is a copy reading as this dependency says: held back, with why, or no
// longer held back. Nothing else about it changes. No attempt is counted and no
// retry is moved, because nothing was tried.
func (d parentDependency) recordedOn(l Location) Location {
	wasHeldBack := l.Blocked != ""
	switch {
	case d.holdsBack():
		l.Blocked, l.BlockedBy, l.Detail = d.state, d.generation, d.detail()
	case wasHeldBack:
		l.Blocked, l.BlockedBy, l.Detail = "", "", ""
	}
	return l
}

// deferral is the record of a send to named that this dependency put off.
func (d parentDependency) deferral(named Location) Location {
	named.Status = "deferred"
	return d.recordedOn(named)
}

// generationStanding says what one generation's copy on a destination means for a
// delta built on it. Pure.
func generationStanding(generation *chainLink, destID string) parentDependency {
	generationID := generation.backup.ID
	waiting := parentDependency{state: BlockedParentWaiting, generation: generationID}
	index, recorded := copyIndex(generation.copies, destID)
	if !recorded {
		waiting.unsent = true
		return waiting
	}
	l := generation.copies[index]
	neverSent := generation.backup.Verified == verifiedFailed && l.Status != LocationIncomplete
	switch {
	case l.Healthy():
		return parentDependency{}
	case l.awaitsReplacing():
		return parentDependency{state: BlockedParentDamaged, generation: generationID}
	case l.GaveUp:
		return parentDependency{state: BlockedParentFailed, generation: generationID, cause: l.Detail}
	case neverSent:
		return parentDependency{state: BlockedParentFailed, generation: generationID, cause: causeSourceFailed}
	}
	return waiting
}

// chainWalk is the generations a delta is built on, nearest first, and how the walk
// down them ended: at a baseline, or broken, with the Blocked value that says how
// and the generation it stopped at.
type chainWalk struct {
	generations []*chainLink
	brokenBy    string
	brokenAt    string
}

func (w chainWalk) broken(by, at string) chainWalk {
	w.brokenBy, w.brokenAt = by, at
	return w
}

// generationsUnder walks the chain under a delta, one exact id at a time. It takes
// no more than maxGenerationsUnder steps and visits no generation twice, whatever
// the manifests say. A catalog that could not be asked ends the walk as a wait, not
// as a finding.
func generationsUnder(step chainStep, lookup generationLookup) chainWalk {
	walk := chainWalk{}
	walked := map[string]bool{step.BackupID: true}
	for step.Incremental && step.Parent != "" {
		parentID := step.Parent
		if walked[parentID] {
			return walk.broken(BlockedChainLoop, parentID)
		}
		if len(walk.generations) == maxGenerationsUnder {
			return walk.broken(BlockedChainTooDeep, parentID)
		}
		parent, err := lookup(parentID)
		if errors.Is(err, store.ErrNotFound) {
			return walk.broken(BlockedParentMissing, parentID)
		}
		if err != nil {
			return walk.broken(BlockedParentWaiting, parentID)
		}
		walked[parentID] = true
		walk.generations = append(walk.generations, parent)
		step = parent.step
	}
	return walk
}

// parentDependency says what, on this destination, stands between a delta and its
// copy. Every generation under it is looked at, not only its parent: the nearest one
// that only a person can put right decides, then a chain that cannot be followed,
// and failing both the nearest generation still on its way.
func (e *Engine) parentDependency(manBytes []byte, destID string) parentDependency {
	return dependencyUnder(manBytes, destID, e.chainGeneration)
}

// dependencyUnder is parentDependency over whatever lookup reads generations from.
func dependencyUnder(manBytes []byte, destID string, lookup generationLookup) parentDependency {
	var step chainStep
	if err := json.Unmarshal(manBytes, &step); err != nil {
		return parentDependency{}
	}
	return generationsUnder(step, lookup).dependencyOn(destID)
}

// dependencyOn says what on one destination the walked chain means for the delta
// on top of it. The walk is the same for every destination; where each generation's
// copy stands is not.
func (w chainWalk) dependencyOn(destID string) parentDependency {
	waiting := parentDependency{}
	for _, generation := range w.generations {
		standing := generationStanding(generation, destID)
		if standing.needsSomeone() {
			return standing
		}
		if !waiting.holdsBack() {
			waiting = standing
		}
	}
	chainEnd := parentDependency{state: w.brokenBy, generation: w.brokenAt}
	if chainEnd.needsSomeone() || !waiting.holdsBack() {
		return chainEnd
	}
	return waiting
}

// mirrorMissingAncestors sends a delta's generations to these destinations before
// the delta itself, oldest first. A generation that still does not get there is
// reported by the delta's own copy, through parentDependency. One whose copy failed
// its check is not replaced on the way to something else: that happens only when
// someone sends that generation itself.
func (e *Engine) mirrorMissingAncestors(ctx context.Context, b *store.Backup, destIDs []string, overrideWindow bool) {
	var step chainStep
	if err := json.Unmarshal([]byte(b.ManifestJSON), &step); err != nil {
		return
	}
	for _, generation := range slices.Backward(generationsUnder(step, e.chainGeneration).generations) {
		for _, destID := range destIDs {
			standing := generationStanding(generation, destID)
			if !standing.holdsBack() || standing.state == BlockedParentDamaged {
				continue
			}
			if _, merr := e.MirrorExisting(ctx, generation.backup.ID, []string{destID}, overrideWindow); merr != nil && !errors.Is(merr, ErrNothingToMirror) {
				e.logf(b.ID, "WARN", "Could not send parent generation %s first: %v", short(generation.backup.ID), merr)
			}
		}
	}
}

// DrainOffsite sends every pending copy that is due, oldest backup first so a parent
// goes before its delta, one upload at a time so a small server is not swamped. It
// returns how many mirrors it ran.
//
// The pending backups are read a page at a time, in the slim form
// Store.ListOffsitePending returns: deciding whether a copy is due needs where the
// copies stand and what each backup is built on, and a send loads the rest itself.
func (e *Engine) DrainOffsite(ctx context.Context, now time.Time) int {
	sweep := &drainSweep{engine: e, now: now, generations: newSweepGenerations(e.chainGeneration)}
	after := store.BackupCursor{}
	for !sweep.stopped {
		page, err := e.Store.ListOffsitePending(after, offsiteDrainPage, chainManifestFields)
		if err != nil || len(page) == 0 {
			break
		}
		sweep.drain(ctx, page)
		last := page[len(page)-1]
		after = store.BackupCursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	return sweep.ran
}

// drainSweep is one pass of the drain over the pending copies.
type drainSweep struct {
	engine      *Engine
	now         time.Time
	open        map[string]bool // set at the first pending backup: nothing pending reads no destination
	generations *sweepGenerations
	ran         int
	stopped     bool
}

// drain works through one page of pending backups. The page is itself the newest
// reading of each backup on it, so it is remembered: a delta's generations are
// often on the page with it.
func (sweep *drainSweep) drain(ctx context.Context, page []*store.Backup) {
	if sweep.open == nil {
		sweep.open = sweep.engine.destinationsOpenNow(sweep.now)
	}
	links := make([]*chainLink, 0, len(page))
	for _, pending := range page {
		link := linkOf(pending)
		sweep.generations.remember(link)
		links = append(links, link)
	}
	for _, link := range links {
		if sweep.stopped {
			return
		}
		sweep.drainBackup(ctx, link)
	}
}

// drainBackup sends one backup's due copies. The chain under it is walked once
// for all of its copies, and not at all when none of them is still to be sent.
// What it changes in the catalog it also drops from what the sweep remembers: the
// note of why a copy waits changes this backup alone, and a send may also have
// sent the generations under it.
func (sweep *drainSweep) drainBackup(ctx context.Context, pending *chainLink) {
	under := sync.OnceValue(func() chainWalk {
		return generationsUnder(pending.step, sweep.generations.lookup)
	})
	due, standing := sweep.engine.offsiteDue(pending.backup, sweep.open, sweep.now, under)
	if sweep.engine.noteStanding(pending.backup, standing) {
		sweep.generations.forget(pending.backup.ID)
	}
	for _, destID := range due {
		if ctx.Err() != nil {
			sweep.stopped = true
			return
		}
		sweep.engine.drainOne(ctx, pending.backup, destID)
		sweep.generations.forgetAll()
		sweep.ran++
	}
}

// destinationsOpenNow lists the enabled destinations inside their upload window. A
// destination whose settings cannot be read counts as open, so the attempt fails
// and records why instead of the copy waiting without a word.
func (e *Engine) destinationsOpenNow(now time.Time) map[string]bool {
	open := map[string]bool{}
	dests, err := e.Store.ListDestinations()
	if err != nil {
		return open
	}
	for _, d := range dests {
		if !d.Enabled {
			continue
		}
		cfg, cerr := e.destConfig(d)
		if cerr != nil {
			open[d.ID] = true
			continue
		}
		policy := parseUploadPolicy(cfg)
		open[d.ID] = inUploadWindow(policy.Start, policy.End, now)
	}
	return open
}

// offsiteDue lists the destinations this backup should be sent to now, and says for
// every unfinished copy where it stands with the generations under the backup. A
// source that failed verification is not sent anywhere. A copy whose archive is
// already on its destination is still due then: finishing it sends nothing from
// that source, and its own bytes are read back first (DBC-004). A delta held back
// by a generation under it is not due, and uses no attempt. under walks the chain
// below the backup, and is asked only when a copy is still to be sent.
func (e *Engine) offsiteDue(b *store.Backup, open map[string]bool, now time.Time, under func() chainWalk) (due []string, standing map[string]parentDependency) {
	sourceFailed := b.Verified == verifiedFailed
	standing = map[string]parentDependency{}
	for _, l := range e.locations(b) {
		if !awaitsSending(l) {
			continue
		}
		dependency := under().dependencyOn(l.DestID)
		standing[l.DestID] = dependency
		needsFailedSource := sourceFailed && l.Status != LocationIncomplete
		timeToSend := l.NextAttemptAt <= now.Unix() && !needsFailedSource && open[l.DestID]
		if timeToSend && !dependency.blocksSend() {
			due = append(due, l.DestID)
		}
	}
	return due, standing
}

// awaitsSending reports whether a copy is one the drain still has to finish.
func awaitsSending(l Location) bool {
	return l.Kind == "dest" && needsPublishing(l.Status) && !l.GaveUp
}

// noteStanding makes each unfinished copy say what holds it back, or stop saying
// so once nothing does, so the wait can be seen and acted on (DBC-007). A copy that
// already reads right is left alone: a wait costs one write, not one every sweep.
// It reports whether it set out to change the record, which is when a reading of
// this backup taken before is no longer the catalog's.
func (e *Engine) noteStanding(b *store.Backup, standing map[string]parentDependency) (revises bool) {
	if _, revised := withStanding(e.locations(b), standing); len(revised) == 0 {
		return false
	}
	var newlyStuck []Location
	err := e.Store.ReviseBackupLocations(b.ID, func(current store.BackupCopies) (string, error) {
		locs, revised := withStanding(storedLocations(current.LocationsJSON), standing)
		if len(revised) == 0 {
			return current.LocationsJSON, nil
		}
		newlyStuck = stuckCopies(revised)
		return mustJSON(locs), nil
	})
	if err != nil {
		e.logf(b.ID, "WARN", "Could not record why an offsite copy is waiting: %v", err)
		return true
	}
	for _, l := range newlyStuck {
		e.logf(b.ID, "WARN", "The copy on %s is not being sent: %s", l.Name, l.Detail)
	}
	return true
}

// withStanding returns locs with every unfinished copy reading as its dependency
// says, and the copies that now read differently for it. Pure.
func withStanding(locs []Location, standing map[string]parentDependency) (updated, revised []Location) {
	updated = slices.Clone(locs)
	for index, l := range updated {
		dependency, known := standing[l.DestID]
		if !known || !awaitsSending(l) {
			continue
		}
		updated[index] = dependency.recordedOn(l)
		if !sameStanding(updated[index], l) {
			revised = append(revised, updated[index])
		}
	}
	return updated, revised
}

func sameStanding(a, b Location) bool {
	return a.Blocked == b.Blocked && a.BlockedBy == b.BlockedBy && a.Detail == b.Detail
}

// stuckCopies lists the copies whose wait only a person can end. Pure.
func stuckCopies(locs []Location) []Location {
	var stuck []Location
	for _, l := range locs {
		if (parentDependency{state: l.Blocked}).needsSomeone() {
			stuck = append(stuck, l)
		}
	}
	return stuck
}

// drainOne runs one automatic attempt. Someone else mirroring this backup, or having
// finished it since the list was read, is not a failure of this copy. The attempt
// saves its own outcome for this destination; only a copy that needs an archive
// which no longer exists is left for here to give up on.
func (e *Engine) drainOne(ctx context.Context, b *store.Backup, destID string) {
	_, err := e.MirrorExisting(ctx, b.ID, []string{destID}, false)
	switch {
	case err == nil, errors.Is(err, ErrMirrorBusy), errors.Is(err, ErrNothingToMirror):
		return
	case errors.Is(err, ErrMirrorSourceGone):
		e.giveUpOnCopy(b, destID, err)
	default:
		e.logf(b.ID, "WARN", "Automatic offsite send failed: %v", err)
	}
}

// giveUpOnCopy stops retrying a copy that cannot succeed, and says so where the copy
// is shown. Send offsite now can still try it deliberately. Nobody is told of a
// give-up the catalog does not hold: the drain would go on trying all the same.
func (e *Engine) giveUpOnCopy(b *store.Backup, destID string, cause error) {
	var abandoned string
	err := e.Store.ReviseBackupLocations(b.ID, func(current store.BackupCopies) (string, error) {
		locs := storedLocations(current.LocationsJSON)
		index, found := copyIndex(locs, destID)
		if !found {
			return current.LocationsJSON, nil
		}
		locs[index].GaveUp = true
		locs[index].Detail = cause.Error()
		locs[index].Blocked, locs[index].BlockedBy = "", ""
		abandoned = locs[index].Name
		return mustJSON(locs), nil
	})
	if err != nil {
		e.logf(b.ID, "WARN", "Could not record that the offsite copy was given up: %v", err)
		return
	}
	if abandoned == "" {
		return
	}
	e.announceGiveUp(b, abandoned, cause.Error())
}

// announceAbandoned says which copies a send found it can never finish. It is
// called once their records are saved, for the reason giveUpOnCopy waits.
func (e *Engine) announceAbandoned(b *store.Backup, sent []Location) {
	for _, l := range sent {
		if !l.GaveUp {
			continue
		}
		e.announceGiveUp(b, l.Name, l.Detail)
	}
}

func (e *Engine) announceGiveUp(b *store.Backup, destName, reason string) {
	e.logf(b.ID, "ERR", "Stopped trying to send this backup to %s: %s", destName, reason)
	e.notify(notify.KindNoOffsite, "Offsite copy cannot be sent: "+b.TargetName,
		fmt.Sprintf("%s cannot be sent to %s: %s. This destination has no usable copy of this backup.", b.TargetName, destName, reason))
}

// alertOnRepeatedFailures reports each copy that has now failed often enough.
func (e *Engine) alertOnRepeatedFailures(targetName string, alert []Location) {
	for _, l := range alert {
		e.notify(notify.KindNoOffsite, "Offsite copy still failing: "+targetName,
			fmt.Sprintf("The copy of %s on %s has failed %d times (%s). DockBack keeps trying, at most once a day.", targetName, l.Name, l.Attempts, l.Detail))
	}
}
